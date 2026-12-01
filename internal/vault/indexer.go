package vault

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/stellar/go-stellar-sdk/support/log"

	"github.com/stellar/stellar-disbursement-platform-backend/db"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/data"
	"github.com/stellar/stellar-disbursement-platform-backend/internal/stellar"

	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
)

const (
	// defaultBatchLimit is how many events one getEvents call asks for. RPC
	// caps this server-side; 200 keeps a single response small enough to apply
	// inside one transaction without a long-held write lock.
	defaultBatchLimit uint = 200

	// maxBatchesPerRun bounds the work one tick does while still letting a
	// bootstrap replay catch up quickly. Each batch commits on its own, so
	// progress survives a crash mid-run, and a tenant with a long backlog
	// cannot monopolise the scheduler.
	maxBatchesPerRun = 20

	// windowProbeMargin backs the window probe off the latest ledger.
	//
	// GetLatestLedgerSequence reports Core's ledger, but RPC's *event* index
	// can be a ledger or two behind it, and asking for events at a ledger the
	// index has not reached yet is rejected as out of range. Backing off ~10
	// minutes is far inside the ~120,960-ledger retention window, so it costs
	// nothing and removes the race.
	windowProbeMargin uint32 = 120

	// getEventsLedgerScanCap is the real server's documented per-request
	// ledger-scan limit: stellar-rpc's getEvents scans at most this many
	// ledgers forward from the resume point before it must return, no matter
	// how few matching events (even zero) it found in that span. This is
	// independent of the event-count Limit in defaultBatchLimit.
	//
	// A short or empty page is therefore not proof the scan reached the real
	// window end — only proof it reached the end of *this* bounded slice.
	// runBatch must keep asking (within maxBatchesPerRun) until the scanned
	// position is actually close to the tip; see tipProximityLedgers.
	getEventsLedgerScanCap uint32 = 10_000

	// tipProximityLedgers is how close the position runBatch has actually
	// scanned to must be to the freshest tip any getEvents response in this
	// run reported, before the run counts as having reached the window's
	// real end (for both continuing to page and for the snapshot gate in
	// Run).
	//
	// It exists only to tolerate ledgers that close *during* the run itself,
	// after window.Latest was captured — not to paper over the scan-cap gap
	// above, which runBatch's paging already closes. Measured round-trips to
	// testnet RPC for one getEvents call were 0.6-1.9s here; even a run that
	// takes the full maxBatchesPerRun (20) calls at the slow end of that
	// finishes in well under a minute, during which at most ~12 ledgers close
	// at Stellar's ~5s close time. 24 ledgers (~2 minutes) is roughly double
	// that measured worst case.
	//
	// Residual edge case, accepted rather than chased: a vault whose
	// `initialized` event falls within these last ~24 ledgers at the moment
	// of the very first indexing run — created mere seconds before the
	// indexer's first tick — can still be snapshotted before that event is
	// read. See docs/VAULT_DESIGN.md §10.4.
	tipProximityLedgers uint32 = 24
)

// RPCClient is the slice of internal/stellar.RPCClient the indexer uses.
// Declaring it here rather than taking the full interface keeps the indexer's
// mock small and makes its RPC surface explicit: three reads, no writes.
// SimulateTransaction is used only to read contract state for a summary
// snapshot (snapshot.go); nothing is ever submitted.
type RPCClient interface {
	GetEvents(ctx context.Context, request protocol.GetEventsRequest) (*protocol.GetEventsResponse, error)
	GetLatestLedgerSequence(ctx context.Context) (uint32, error)
	SnapshotRPCClient
}

// Indexer reads a vault contract's events into the current tenant's schema.
//
// It holds no tenant identity of its own. The scheduler puts the tenant in
// context and the models' connection pool is routed to that tenant's schema,
// so every read and write below — including the cursor — is per-tenant by
// construction rather than by a filter that could be forgotten.
type Indexer struct {
	rpcClient       RPCClient
	models          *data.Models
	contractID      string
	indexFromLedger uint32
	batchLimit      uint
	// now is the clock for the snapshot backoff. Tests replace it.
	now func() time.Time
}

// NewIndexer builds an indexer for one vault contract.
func NewIndexer(rpcClient RPCClient, models *data.Models, contractID string, indexFromLedger uint32) (*Indexer, error) {
	if rpcClient == nil {
		return nil, errors.New("rpcClient is required for NewIndexer")
	}
	if models == nil {
		return nil, errors.New("models is required for NewIndexer")
	}
	if contractID == "" {
		return nil, errors.New("contractID is required for NewIndexer")
	}

	return &Indexer{
		rpcClient:       rpcClient,
		models:          models,
		contractID:      contractID,
		indexFromLedger: indexFromLedger,
		batchLimit:      defaultBatchLimit,
		now:             time.Now,
	}, nil
}

// Result reports what one run did, for logging and metrics.
type Result struct {
	// EventsRead is how many events RPC returned.
	EventsRead int
	// EventsApplied is how many were new and therefore projected. The
	// difference from EventsRead is replayed events, which is the normal
	// steady state after a retry, not an error.
	EventsApplied int
	// EventsSkipped counts events whose type this build does not know.
	EventsSkipped int
	// Anomalies counts projections that found no row to update — the symptom
	// of a retention gap, where a settling event's `registered` event aged out
	// before it could be read.
	Anomalies int
	// LastLedger is how far indexing has now scanned.
	LastLedger int32
	// LatestLedger is the chain tip RPC reported.
	LatestLedger uint32
	// Degraded is true when this vault has a known, unrecoverable gap.
	Degraded bool
	// SummaryUpdatesMissed counts, per event type, events whose vault_state
	// update found no summary row to apply to. The update is a no-op either
	// way; this makes it visible (logged and exported as a counter).
	SummaryUpdatesMissed map[EventType]int
	// Snapshot is what the summary snapshot step did this run.
	Snapshot SnapshotOutcome
	// TokenMetadata is what the token symbol/decimals backfill step did this
	// run.
	TokenMetadata TokenMetadataOutcome
}

// TokenMetadataOutcome is what one run's token metadata backfill step did.
type TokenMetadataOutcome string

const (
	// TokenMetadataNotNeeded: no summary row yet, or both fields are already
	// known.
	TokenMetadataNotNeeded TokenMetadataOutcome = ""
	// TokenMetadataFetched: at least one of symbol/decimals was read and
	// stored this run.
	TokenMetadataFetched TokenMetadataOutcome = "fetched"
	// TokenMetadataFailed: a summary row exists and is missing at least one
	// of the two fields, but neither read succeeded this run.
	TokenMetadataFailed TokenMetadataOutcome = "failed"
)

// SnapshotOutcome is what one run's summary snapshot step did.
type SnapshotOutcome string

const (
	// SnapshotNotNeeded: a summary row exists, or the run did not reach the
	// chain tip (an `initialized` event might still be ahead).
	SnapshotNotNeeded SnapshotOutcome = ""
	// SnapshotDeferred: needed, but the backoff has not elapsed.
	SnapshotDeferred SnapshotOutcome = "deferred"
	// SnapshotTaken: the summary was created from contract state.
	SnapshotTaken SnapshotOutcome = "taken"
	// SnapshotDiscarded: read successfully, but a row appeared meanwhile, so
	// the snapshot was not written.
	SnapshotDiscarded SnapshotOutcome = "discarded"
	// SnapshotFailed: the read failed; the failure is recorded for backoff.
	SnapshotFailed SnapshotOutcome = "failed"
	// SnapshotRefreshed: an existing summary was overwritten from contract
	// state after a retention gap, correcting totals a delta-only event
	// cannot.
	SnapshotRefreshed SnapshotOutcome = "refreshed"
)

// LagLedgers is how far behind the chain tip indexing is. This is the value
// the lag metric and its alert are built on.
func (r Result) LagLedgers() uint32 {
	if r.LastLedger < 0 || uint32(r.LastLedger) >= r.LatestLedger {
		return 0
	}
	return r.LatestLedger - uint32(r.LastLedger)
}

// ledgerWindow is the range of ledgers RPC can currently serve events for.
type ledgerWindow struct {
	Oldest uint32
	Latest uint32
}

// Run indexes everything currently available, in batches.
//
// The order of operations is the whole correctness argument:
//
//  1. Establish the retention window *before* fetching, so an out-of-window
//     resume point is detected and recorded rather than retried. RPC rejects a
//     start ledger below oldestLedger, and a naive implementation would fail,
//     leave the cursor untouched, and fail identically on every subsequent
//     tick — a retry loop over data that is gone for good.
//  2. Fetch a batch from the cursor.
//  3. Apply the batch and advance the cursor in **one** transaction.
func (idx *Indexer) Run(ctx context.Context) (*Result, error) {
	window, err := idx.describeWindow(ctx)
	if err != nil {
		return nil, fmt.Errorf("describing the RPC event window: %w", err)
	}

	state, err := idx.resumePoint(ctx, window)
	if err != nil {
		return nil, fmt.Errorf("establishing the resume point: %w", err)
	}

	result := Result{
		LastLedger:   state.LastLedger,
		LatestLedger: window.Latest,
		Degraded:     state.Status == data.VaultIndexerStatusDegraded,
	}

	if err := idx.refreshStateAfterGap(ctx, state, &result); err != nil {
		return nil, err
	}

	// reachedTip is true only when RPC had nothing more to return. A run that
	// stopped at maxBatchesPerRun has not scanned the whole window, so an
	// `initialized` event may still be ahead and a snapshot would be premature.
	//
	// runBatch itself only reports "nothing more" once the scanned position is
	// within tipProximityLedgers of the freshest tip it has seen (see its
	// comment), so reachedTip alone already implies that proximity. The
	// explicit check below, right before the one place that decision matters,
	// is a second named guard rather than an inherited side effect: it is
	// what (and all that) snapshotIfMissing relies on.
	reachedTip := false
	for batch := 0; batch < maxBatchesPerRun; batch++ {
		more, err := idx.runBatch(ctx, state, &result)
		if err != nil {
			return nil, err
		}
		if !more {
			reachedTip = true
			break
		}

		// Re-read the position for the next batch, so each iteration resumes
		// from what was actually committed rather than from an in-memory
		// guess.
		state, err = idx.models.Vault.GetIndexerState(ctx, idx.models.DBConnectionPool, idx.contractID)
		if err != nil {
			return nil, fmt.Errorf("re-reading the vault cursor between batches: %w", err)
		}
		result.LastLedger = state.LastLedger
	}

	// The named guard snapshotIfMissing actually relies on: no summary row,
	// and the scanned position within tipProximityLedgers of the freshest
	// tip observed this run — not merely "runBatch said stop". int64 avoids
	// any unsigned wraparound if the two ever disagree about which is ahead.
	closeToTip := int64(result.LatestLedger)-int64(result.LastLedger) <= int64(tipProximityLedgers)

	if reachedTip && closeToTip {
		if err := idx.snapshotIfMissing(ctx, window, &result); err != nil {
			return nil, err
		}
	}

	idx.backfillTokenMetadataIfMissing(ctx, &result)

	return &result, nil
}

// backfillTokenMetadataIfMissing reads a vault's token symbol() and
// decimals() once a summary row for it exists, and again on every later run
// while either is still unknown (docs/VAULT_DESIGN.md §11).
//
// Neither the contract's config nor any event carries a token symbol or
// decimals, so this is independent of, and runs after, everything else in
// Run: whether the row was just created by an `initialized` event this tick,
// by a summary snapshot, or already existed, the check is the same — read
// the row, and if a field is missing, try to fill it. A failed attempt never
// fails the run; it is simply retried on a later tick.
//
// It shares the summary snapshot's backoff clock (snapshot_next_attempt_at)
// rather than inventing a parallel one: both are reads of the same RPC
// endpoint, and retrying this one every tick while that endpoint is already
// known to be down would only add load without changing the outcome.
func (idx *Indexer) backfillTokenMetadataIfMissing(ctx context.Context, result *Result) {
	pool := idx.models.DBConnectionPool

	state, err := idx.models.Vault.GetState(ctx, pool, idx.contractID)
	if err != nil {
		// No summary row yet (the common case before bootstrap), or a DB
		// error reading it: either way there is nothing yet to attach
		// metadata to, and a DB error here is surfaced on the next call that
		// actually needs the row. This step is best-effort by design.
		return
	}
	if state.TokenSymbol != nil && state.TokenDecimals != nil {
		return
	}

	indexerState, err := idx.models.Vault.GetIndexerState(ctx, pool, idx.contractID)
	if err != nil {
		return
	}
	if next := indexerState.SnapshotNextAttemptAt; next != nil && idx.now().Before(*next) {
		return
	}

	symbol, decimals := FetchTokenMetadata(ctx, idx.rpcClient, state.TokenAddress)
	if symbol == nil && decimals == nil {
		result.TokenMetadata = TokenMetadataFailed
		return
	}

	if err := idx.models.Vault.UpdateTokenMetadata(ctx, pool, idx.contractID, symbol, decimals); err != nil {
		log.Ctx(ctx).Warnf("vault %s: storing token metadata failed: %v", idx.contractID, err)
		return
	}
	result.TokenMetadata = TokenMetadataFetched
}

// snapshotIfMissing creates the vault summary from contract state when the
// whole retention window has been scanned and no `initialized` event created
// it (docs/VAULT_DESIGN.md §10).
//
// An RPC failure here never fails the run: the event batches already
// committed stay committed, the failure is recorded as a category with a
// backoff, and /status reports it. Only a database failure is returned.
func (idx *Indexer) snapshotIfMissing(ctx context.Context, window ledgerWindow, result *Result) error {
	pool := idx.models.DBConnectionPool

	_, err := idx.models.Vault.GetState(ctx, pool, idx.contractID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, data.ErrRecordNotFound) {
		return fmt.Errorf("checking for a vault summary: %w", err)
	}

	state, err := idx.models.Vault.GetIndexerState(ctx, pool, idx.contractID)
	if err != nil {
		return fmt.Errorf("reading the snapshot backoff: %w", err)
	}
	now := idx.now()
	if state.SnapshotNextAttemptAt != nil && now.Before(*state.SnapshotNextAttemptAt) {
		result.Snapshot = SnapshotDeferred
		return nil
	}

	snapshot, err := ReadContractSnapshot(ctx, idx.rpcClient, idx.contractID)
	if err != nil {
		category := data.SnapshotErrorSimulationFailed
		var snapErr *SnapshotError
		if errors.As(err, &snapErr) {
			category = snapErr.Category
		}
		next := now.Add(SnapshotBackoff(state.SnapshotAttempts + 1))
		// The full error is logged, not stored: it can carry the RPC URL.
		log.Ctx(ctx).Warnf("vault %s: summary snapshot failed (%s), next attempt at %s: %v",
			idx.contractID, category, next.UTC().Format(time.RFC3339), err)
		if recErr := idx.models.Vault.RecordSnapshotFailure(ctx, pool, idx.contractID, category, next); recErr != nil {
			return fmt.Errorf("recording the snapshot failure: %w", recErr)
		}
		result.Snapshot = SnapshotFailed
		return nil
	}

	// Where the unindexed history ends: the ledger before the first one this
	// deployment scanned. Older rows did not record that ledger, so the
	// current retention floor stands in, and the reason says so.
	firstIndexed := int32(window.Oldest)
	approximate := true
	if state.StartLedger != nil {
		firstIndexed, approximate = *state.StartLedger, false
	}
	gapTo := firstIndexed - 1
	reason := fmt.Sprintf(
		"the vault was created before ledger %d, the first ledger this deployment indexed, so its summary "+
			"was read from contract state at ledger %d. Recipients registered before ledger %d are not listed: "+
			"the contract cannot enumerate them. Balances and totals come from the contract.",
		firstIndexed, snapshot.Ledger, firstIndexed)
	if approximate {
		reason += fmt.Sprintf(" The first indexed ledger was not recorded for this vault; ledger %d is the RPC "+
			"retention floor when the snapshot was taken, an upper bound.", firstIndexed)
	}

	inserted := false
	err = db.RunInTransaction(ctx, pool, nil, func(dbTx db.DBTransaction) error {
		var txErr error
		inserted, txErr = idx.models.Vault.InsertSnapshotState(ctx, dbTx, data.VaultState{
			ContractID:     idx.contractID,
			AdminAddress:   snapshot.Admin,
			TokenAddress:   snapshot.Token,
			Deadline:       snapshot.Deadline,
			TotalAllocated: snapshot.TotalAllocated,
			TotalClaimed:   snapshot.TotalClaimed,
			Balance:        snapshot.Balance,
			SnapshotLedger: int32(snapshot.Ledger),
		})
		if txErr != nil {
			return fmt.Errorf("inserting the snapshot: %w", txErr)
		}
		if !inserted {
			return nil
		}
		if markErr := idx.models.Vault.MarkSnapshotBootstrapped(ctx, dbTx, idx.contractID, gapTo, reason); markErr != nil {
			return fmt.Errorf("marking the vault degraded after the snapshot: %w", markErr)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("writing the vault snapshot: %w", err)
	}

	if !inserted {
		result.Snapshot = SnapshotDiscarded
		return nil
	}

	log.Ctx(ctx).Warnf("vault %s: summary bootstrapped from contract state at ledger %d; marked degraded: %s",
		idx.contractID, snapshot.Ledger, reason)
	result.Snapshot = SnapshotTaken
	result.Degraded = true
	return nil
}

// refreshStateAfterGap corrects vault_state after a retention gap, for the
// same reason snapshotIfMissing creates it: claimed, cancelled and withdrawn
// events apply only a *delta* (ApplyClaim, ApplyCancellation,
// ApplyWithdrawal), so once a gap drops a `registered` event from the base
// those deltas land on, the resulting total is wrong — and nothing in the
// event path ever re-reads the contract to correct it (docs/VAULT_DESIGN.md
// §2.6). This is the write side of that: an absolute re-read, which discards
// whatever wrong total was there rather than nudging it.
//
// It runs on every tick a gap is outstanding, not only the one that detected
// it, under the same backoff as the summary bootstrap (§10.6): a failed
// attempt is retried on the next run rather than tried once and forgotten.
// The trigger is `vault_state.bootstrap_ledger` lagging the gap's own end —
// not a one-shot flag — so it is naturally idempotent: a successful refresh
// always reads at or after the current moment, which is always at or past
// `gap_to_ledger`, so the condition goes false until a *later* gap moves
// `gap_to_ledger` forward again.
//
// Degraded status and the gap bounds are left untouched: the history before
// the gap is still unrecoverable, and this only makes the summary's totals
// correct again, not the claim that nothing was missed.
func (idx *Indexer) refreshStateAfterGap(ctx context.Context, state *data.VaultIndexerState, result *Result) error {
	if state.Status != data.VaultIndexerStatusDegraded || state.GapToLedger == nil {
		return nil
	}

	pool := idx.models.DBConnectionPool

	vaultState, err := idx.models.Vault.GetState(ctx, pool, idx.contractID)
	if errors.Is(err, data.ErrRecordNotFound) {
		// No summary exists yet; that is snapshotIfMissing's job, not this
		// one's.
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking the vault summary before a post-gap refresh: %w", err)
	}
	if vaultState.BootstrapLedger != nil && *vaultState.BootstrapLedger >= *state.GapToLedger {
		// Already refreshed at or past this gap's end.
		return nil
	}

	now := idx.now()
	if state.SnapshotNextAttemptAt != nil && now.Before(*state.SnapshotNextAttemptAt) {
		result.Snapshot = SnapshotDeferred
		return nil
	}

	snapshot, err := ReadContractSnapshot(ctx, idx.rpcClient, idx.contractID)
	if err != nil {
		category := data.SnapshotErrorSimulationFailed
		var snapErr *SnapshotError
		if errors.As(err, &snapErr) {
			category = snapErr.Category
		}
		next := now.Add(SnapshotBackoff(state.SnapshotAttempts + 1))
		log.Ctx(ctx).Warnf("vault %s: post-gap summary refresh failed (%s), next attempt at %s: %v",
			idx.contractID, category, next.UTC().Format(time.RFC3339), err)
		if recErr := idx.models.Vault.RecordSnapshotFailure(ctx, pool, idx.contractID, category, next); recErr != nil {
			return fmt.Errorf("recording the post-gap refresh failure: %w", recErr)
		}
		result.Snapshot = SnapshotFailed
		return nil
	}

	err = db.RunInTransaction(ctx, pool, nil, func(dbTx db.DBTransaction) error {
		if refreshErr := idx.models.Vault.RefreshStateFromSnapshot(ctx, dbTx, data.VaultState{
			ContractID:     idx.contractID,
			AdminAddress:   snapshot.Admin,
			TokenAddress:   snapshot.Token,
			Deadline:       snapshot.Deadline,
			TotalAllocated: snapshot.TotalAllocated,
			TotalClaimed:   snapshot.TotalClaimed,
			Balance:        snapshot.Balance,
			SnapshotLedger: int32(snapshot.Ledger),
		}); refreshErr != nil {
			return fmt.Errorf("refreshing the vault summary: %w", refreshErr)
		}
		return idx.models.Vault.ClearSnapshotBackoff(ctx, dbTx, idx.contractID)
	})
	if err != nil {
		return fmt.Errorf("writing the post-gap vault summary refresh: %w", err)
	}

	log.Ctx(ctx).Warnf(
		"vault %s: summary refreshed from contract state at ledger %d after a retention gap ending at ledger %d",
		idx.contractID, snapshot.Ledger, *state.GapToLedger)
	result.Snapshot = SnapshotRefreshed
	return nil
}

// describeWindow asks RPC which ledgers it can still serve events for.
//
// It probes at `latest - windowProbeMargin` rather than parsing the
// out-of-range error from a speculative fetch. That keeps the gap decision
// deterministic: the window is known before any resume point is used, so there
// is no path on which an aged-out cursor turns into a repeating failure.
func (idx *Indexer) describeWindow(ctx context.Context) (ledgerWindow, error) {
	latest, err := idx.rpcClient.GetLatestLedgerSequence(ctx)
	if err != nil {
		return ledgerWindow{}, fmt.Errorf("getting the latest ledger: %w", err)
	}

	probeFrom := uint32(1)
	if latest > windowProbeMargin {
		probeFrom = latest - windowProbeMargin
	}

	resp, err := idx.rpcClient.GetEvents(ctx, protocol.GetEventsRequest{
		StartLedger: probeFrom,
		Filters:     idx.filters(),
		Pagination:  &protocol.PaginationOptions{Limit: 1},
		Format:      protocol.FormatJSON,
	})
	if err != nil {
		return ledgerWindow{}, fmt.Errorf("probing the event window at ledger %d: %w", probeFrom, err)
	}
	if resp.OldestLedger == 0 {
		return ledgerWindow{}, fmt.Errorf("RPC reported no oldest ledger, so the retention window is unknown")
	}

	return ledgerWindow{Oldest: resp.OldestLedger, Latest: max(resp.LatestLedger, latest)}, nil
}

// filters is the event filter for every request: this contract, contract
// events only.
//
// Filtering on the event type is what keeps failed invocations out. Contract
// events are emitted only by successful calls — a failure surfaces as a
// `diagnostic` event, which is never requested.
func (idx *Indexer) filters() []protocol.EventFilter {
	return []protocol.EventFilter{{
		EventType:   protocol.EventTypeSet{protocol.EventTypeContract: nil},
		ContractIDs: []string{idx.contractID},
	}}
}

// resumePoint returns the indexing state to resume from, bootstrapping the
// vault on first sight and marking it degraded if its resume point has aged
// out of the retention window.
func (idx *Indexer) resumePoint(ctx context.Context, window ledgerWindow) (*data.VaultIndexerState, error) {
	state, err := idx.models.Vault.GetIndexerState(ctx, idx.models.DBConnectionPool, idx.contractID)
	if err != nil && !errors.Is(err, data.ErrRecordNotFound) {
		return nil, fmt.Errorf("reading the vault indexer state: %w", err)
	}
	if errors.Is(err, data.ErrRecordNotFound) {
		return idx.bootstrap(ctx, window)
	}

	// The resume point is the first ledger not yet scanned.
	resumeFrom := uint32(state.LastLedger) + 1
	if resumeFrom >= window.Oldest {
		return state, nil
	}

	// The floor moved past the resume point before anything was actually
	// scanned from it: no batch has ever committed since this position was
	// chosen (last_indexed_at, set only by AdvanceCursor, is still NULL), the
	// vault was never degraded for some other reason, and the drift is
	// within the same tolerance tipProximityLedgers already allows for
	// processing time elsewhere in this file (its own comment's measured
	// testnet round-trips apply equally here — this is the same window
	// drifting during the same kind of RPC round-trips, just observed from
	// the floor end instead of the tip end).
	//
	// In that state last_ledger/start_ledger were never more than "where
	// bootstrap happened to start," not a promise that anything before them
	// had been examined. A vault cannot have had events before it existed,
	// so re-basing to the new floor — exactly what bootstrap would choose if
	// it ran right now — is correct; recording a gap here would claim
	// recipients were lost in a span the vault could never have had any.
	// Only a position that had already made real progress, or has been
	// stuck for longer than normal processing jitter explains, is a genuine
	// gap (below).
	if state.Status == data.VaultIndexerStatusHealthy && state.LastIndexedAt == nil &&
		window.Oldest-resumeFrom <= tipProximityLedgers {
		log.Ctx(ctx).Infof(
			"vault %s: retention floor moved to %d before any batch committed since bootstrap at %d; re-basing rather than recording a gap",
			idx.contractID, window.Oldest, resumeFrom)

		if err := idx.models.Vault.RebaseIndexerStart(ctx, idx.models.DBConnectionPool, idx.contractID, window.Oldest); err != nil {
			return nil, fmt.Errorf("re-basing the vault indexer start: %w", err)
		}
		rebased, err := idx.models.Vault.GetIndexerState(ctx, idx.models.DBConnectionPool, idx.contractID)
		if err != nil {
			return nil, fmt.Errorf("re-reading the vault indexer state after re-basing: %w", err)
		}
		return rebased, nil
	}

	// Events were emitted in [resumeFrom, window.Oldest-1] that RPC can no
	// longer serve. Since the event log is the only way to discover
	// recipients, the identity of anyone registered in that span is
	// permanently unrecoverable — no retry can fix it, so the vault is marked
	// degraded and indexing resumes at the window edge.
	gapTo := window.Oldest - 1
	reason := fmt.Sprintf(
		"events in ledgers %d-%d fell outside the RPC retention window before they were indexed; "+
			"recipients registered in that range may be missing. On-chain funds are unaffected.",
		resumeFrom, gapTo)

	log.Ctx(ctx).Warnf("vault %s indexer degraded: %s", idx.contractID, reason)

	if err := idx.models.Vault.MarkDegraded(ctx, idx.models.DBConnectionPool,
		idx.contractID, int32(resumeFrom), int32(gapTo), reason); err != nil {
		return nil, fmt.Errorf("marking the vault degraded: %w", err)
	}

	// Resume at the window edge with no cursor, so the next fetch uses
	// StartLedger. The stored cursor is now meaningless.
	if err := idx.models.Vault.AdvanceCursor(ctx, idx.models.DBConnectionPool,
		idx.contractID, "", int32(window.Oldest)-1); err != nil {
		return nil, fmt.Errorf("resetting the cursor to the window edge: %w", err)
	}

	reset, err := idx.models.Vault.GetIndexerState(ctx, idx.models.DBConnectionPool, idx.contractID)
	if err != nil {
		return nil, fmt.Errorf("re-reading the vault indexer state after the gap reset: %w", err)
	}
	return reset, nil
}

// bootstrap creates the indexing row the first time a vault is seen.
//
// If an operator pinned VAULT_INDEX_FROM_LEDGER to a ledger that has already
// aged out, the vault starts life degraded with the gap recorded, rather than
// pretending a full replay happened.
func (idx *Indexer) bootstrap(ctx context.Context, window ledgerWindow) (*data.VaultIndexerState, error) {
	startFrom := window.Oldest
	state := data.VaultIndexerState{
		ContractID: idx.contractID,
		LastCursor: "",
		Status:     data.VaultIndexerStatusHealthy,
	}

	if idx.indexFromLedger > 0 && idx.indexFromLedger < window.Oldest {
		gapFrom := int32(idx.indexFromLedger)
		gapTo := int32(window.Oldest - 1)
		reason := fmt.Sprintf(
			"bootstrap was pinned to ledger %d, which is older than the RPC retention floor %d; "+
				"events before the floor can never be read, so recipients registered then may be missing.",
			idx.indexFromLedger, window.Oldest)

		log.Ctx(ctx).Warnf("vault %s bootstrapped degraded: %s", idx.contractID, reason)

		state.Status = data.VaultIndexerStatusDegraded
		state.GapFromLedger = &gapFrom
		state.GapToLedger = &gapTo
		state.DegradedReason = &reason
	} else if idx.indexFromLedger > 0 {
		startFrom = idx.indexFromLedger
	}

	// last_ledger is the last ledger *scanned*, so it starts one below the
	// first ledger to read. start_ledger is kept so a later summary snapshot
	// can say exactly where the unindexed history ends.
	state.LastLedger = int32(startFrom) - 1
	start := int32(startFrom)
	state.StartLedger = &start

	bootstrapped, err := idx.models.Vault.BootstrapIndexerState(ctx, idx.models.DBConnectionPool, state)
	if err != nil {
		return nil, fmt.Errorf("bootstrapping the vault indexer state: %w", err)
	}

	log.Ctx(ctx).Infof("vault %s indexer bootstrapped from ledger %d (status %s)",
		idx.contractID, startFrom, bootstrapped.Status)

	return bootstrapped, nil
}

// runBatch fetches one page of events and applies it. It reports whether there
// may be more to read.
func (idx *Indexer) runBatch(ctx context.Context, state *data.VaultIndexerState, result *Result) (more bool, err error) {
	request := protocol.GetEventsRequest{
		Filters:    idx.filters(),
		Pagination: &protocol.PaginationOptions{Limit: idx.batchLimit},
		Format:     protocol.FormatJSON,
	}

	// A cursor and a ledger range are mutually exclusive in the RPC API, so
	// the cursor is used when there is one and StartLedger only on the first
	// read after a bootstrap or a gap reset.
	if state.LastCursor != "" {
		cursor, parseErr := protocol.ParseCursor(state.LastCursor)
		if parseErr != nil {
			return false, fmt.Errorf("stored cursor %q is unparseable: %w", state.LastCursor, parseErr)
		}
		request.Pagination.Cursor = &cursor
	} else {
		request.StartLedger = uint32(state.LastLedger) + 1
	}

	resp, err := idx.rpcClient.GetEvents(ctx, request)
	if err != nil {
		return false, fmt.Errorf("fetching vault events: %w", err)
	}

	result.EventsRead += len(resp.Events)
	if resp.LatestLedger > result.LatestLedger {
		result.LatestLedger = resp.LatestLedger
	}

	// The response cursor marks how far the scan reached, which is past the
	// last event when the window end was reached. Advancing to it is what
	// keeps an idle vault from looking like it is falling behind.
	scannedThrough := resp.Cursor
	if scannedThrough == "" {
		// Nothing to record and nowhere new to resume from; wait for the next
		// tick rather than re-reading the same range immediately.
		//
		// result.LastLedger is left untouched here (the stale resume point),
		// so Run's proximity gate still sees the true, unimproved distance to
		// result.LatestLedger and will not treat this as having reached the
		// tip.
		return false, nil
	}

	scannedCursor, err := protocol.ParseCursor(scannedThrough)
	if err != nil {
		return false, fmt.Errorf("response cursor %q is unparseable: %w", scannedThrough, err)
	}

	events, err := idx.decodeBatch(ctx, resp.Events, result)
	if err != nil {
		return false, err
	}

	// Events are applied in ledger order, and the cursor moves with them, in
	// one transaction. A crash anywhere inside rolls back both, so the batch is
	// simply re-fetched; there is no window in which the cursor has advanced
	// past unapplied events.
	err = db.RunInTransaction(ctx, idx.models.DBConnectionPool, nil, func(dbTx db.DBTransaction) error {
		for _, event := range events {
			if applyErr := idx.applyEvent(ctx, dbTx, event, result); applyErr != nil {
				return applyErr
			}
		}

		return idx.models.Vault.AdvanceCursor(ctx, dbTx, idx.contractID, scannedThrough, int32(scannedCursor.Ledger))
	})
	if err != nil {
		return false, fmt.Errorf("applying a vault event batch: %w", err)
	}

	result.LastLedger = int32(scannedCursor.Ledger)

	// A full page always means there may be more right behind it.
	if uint(len(resp.Events)) >= idx.batchLimit {
		return true, nil
	}

	// A short or empty page does *not* by itself mean the window end was
	// reached: RPC caps each call to getEventsLedgerScanCap ledgers scanned,
	// independent of the event count, so a sparse window needs several such
	// calls before the scan is actually caught up. Keep paging — within the
	// run's maxBatchesPerRun budget — until the scanned position is within
	// tipProximityLedgers of the freshest tip any response this run has
	// reported. result.LatestLedger was just updated above from this same
	// response, so the comparison uses the newest information available.
	return int64(result.LatestLedger)-int64(scannedCursor.Ledger) > int64(tipProximityLedgers), nil
}

// decodeBatch decodes a page of events and sorts them into ledger order.
//
// RPC already returns them in that order; sorting anyway makes the ordering a
// property of this code rather than an assumption about the server, which
// matters because the projections are order-dependent — a `claimed` applied
// before its `registered` would find no row.
func (idx *Indexer) decodeBatch(ctx context.Context, infos []protocol.EventInfo, result *Result) ([]*Event, error) {
	events := make([]*Event, 0, len(infos))

	for _, info := range infos {
		event, err := DecodeEvent(info)
		if err != nil {
			if errors.Is(err, ErrUnknownEventType) {
				// Skip rather than fail: see ErrUnknownEventType. Failing here
				// would freeze the cursor on this event forever.
				log.Ctx(ctx).Warnf("vault %s: skipping event %s: %v", idx.contractID, info.ID, err)
				result.EventsSkipped++
				continue
			}
			return nil, fmt.Errorf("decoding vault event %s: %w", info.ID, err)
		}

		// A response carrying another contract's events means the filter was
		// not applied. Projecting them would mix two vaults' state together.
		if event.ContractID != idx.contractID {
			return nil, fmt.Errorf("event %s belongs to contract %s, not %s",
				event.EventID, event.ContractID, idx.contractID)
		}

		events = append(events, event)
	}

	sort.SliceStable(events, func(i, j int) bool {
		return events[i].SortKey().Cmp(events[j].SortKey()) < 0
	})

	return events, nil
}

// applyEvent records an event and projects it, but projects **only** if the
// insert was new.
//
// That conditional is the idempotency guarantee. Polling is at-least-once, so
// a timeout after RPC served a batch, a retried job, or an operator resync all
// re-present events already applied; projecting one twice would double-count a
// balance or resurrect a cancelled allocation.
func (idx *Indexer) applyEvent(ctx context.Context, dbTx db.DBTransaction, event *Event, result *Result) error {
	row := data.VaultEvent{
		EventID:        event.EventID,
		ContractID:     event.ContractID,
		EventType:      string(event.Type),
		Ledger:         event.Ledger,
		LedgerClosedAt: event.LedgerClosedAt,
		TxHash:         event.TxHash,
		Address:        &event.Address,
		Amount:         event.Amount,
		Payload:        event.Payload,
	}

	inserted, err := idx.models.Vault.InsertEvent(ctx, dbTx, row)
	if err != nil {
		return fmt.Errorf("recording vault event: %w", err)
	}
	if !inserted {
		return nil
	}

	if err := idx.project(ctx, dbTx, event, result); err != nil {
		return fmt.Errorf("projecting %s event %s: %w", event.Type, event.EventID, err)
	}

	result.EventsApplied++
	return nil
}

// project applies one event to the allocation and state projections.
func (idx *Indexer) project(ctx context.Context, dbTx db.DBTransaction, event *Event, result *Result) error {
	vaultModel := idx.models.Vault

	switch event.Type {
	case EventTypeInitialized:
		if event.Deadline == nil {
			return errors.New("initialized event has no deadline")
		}
		// Seeds the summary. Totals start at zero because initialize runs
		// before any fund or register, so there is nothing yet to carry over.
		// Insert-only: an existing row (a snapshot, then a resync replaying
		// this event) is always newer and must not be reset to zero.
		if _, err := vaultModel.SeedStateFromEvent(ctx, dbTx, data.VaultState{
			ContractID:     event.ContractID,
			AdminAddress:   event.Address,
			TokenAddress:   event.Token,
			Deadline:       *event.Deadline,
			SnapshotLedger: event.Ledger,
		}); err != nil {
			return fmt.Errorf("seeding the vault state: %w", err)
		}
		return nil

	case EventTypeFunded:
		if event.Balance == nil {
			return errors.New("funded event has no balance")
		}
		// funded publishes the resulting balance, so this is an absolute set
		// rather than a delta.
		update, err := vaultModel.ApplyFundedBalance(ctx, dbTx, event.ContractID, *event.Balance, event.Ledger)
		if err != nil {
			return fmt.Errorf("applying the funded balance: %w", err)
		}
		idx.noteStateUpdate(ctx, event, update, result)
		return nil

	case EventTypeRegistered:
		if event.Amount == nil || event.TotalAllocated == nil {
			return errors.New("registered event is missing an amount or total")
		}
		if err := vaultModel.RegisterAllocation(ctx, dbTx, data.VaultAllocation{
			ContractID:       event.ContractID,
			Recipient:        event.Address,
			Amount:           *event.Amount,
			RegisteredLedger: event.Ledger,
			RegisteredAt:     event.LedgerClosedAt,
			LastEventID:      event.EventID,
		}); err != nil {
			return fmt.Errorf("registering the allocation: %w", err)
		}
		update, err := vaultModel.ApplyTotalAllocated(ctx, dbTx, event.ContractID, *event.TotalAllocated, event.Ledger)
		if err != nil {
			return fmt.Errorf("applying the registered total: %w", err)
		}
		idx.noteStateUpdate(ctx, event, update, result)
		return nil

	case EventTypeClaimed:
		if err := idx.settle(ctx, dbTx, event, data.VaultAllocationStatusClaimed, result); err != nil {
			return err
		}
		update, err := vaultModel.ApplyClaim(ctx, dbTx, event.ContractID, *event.Amount, event.Ledger)
		if err != nil {
			return fmt.Errorf("applying the claim: %w", err)
		}
		idx.noteStateUpdate(ctx, event, update, result)
		return nil

	case EventTypeCancelled:
		if err := idx.settle(ctx, dbTx, event, data.VaultAllocationStatusCancelled, result); err != nil {
			return err
		}
		update, err := vaultModel.ApplyCancellation(ctx, dbTx, event.ContractID, *event.Amount, event.Ledger)
		if err != nil {
			return fmt.Errorf("applying the cancellation: %w", err)
		}
		idx.noteStateUpdate(ctx, event, update, result)
		return nil

	case EventTypeWithdrawn:
		if event.Amount == nil {
			return errors.New("withdrawn event has no amount")
		}
		update, err := vaultModel.ApplyWithdrawal(ctx, dbTx, event.ContractID, *event.Amount, event.Ledger)
		if err != nil {
			return fmt.Errorf("applying the withdrawal: %w", err)
		}
		idx.noteStateUpdate(ctx, event, update, result)
		return nil

	default:
		return fmt.Errorf("%q: %w", event.Type, ErrUnknownEventType)
	}
}

// noteStateUpdate logs and counts an event whose vault_state update found no
// summary row. The update itself is unchanged — it is a no-op either way — but
// a silent no-op is how a vault whose `initialized` event was never indexed
// went unnoticed: every later event updated nothing.
func (idx *Indexer) noteStateUpdate(ctx context.Context, event *Event, update data.StateUpdate, result *Result) {
	if update.RowExists {
		return
	}
	log.Ctx(ctx).Warnf("vault %s: %s event %s found no vault summary row to update; the summary is missing",
		idx.contractID, event.Type, event.EventID)
	if result.SummaryUpdatesMissed == nil {
		result.SummaryUpdatesMissed = map[EventType]int{}
	}
	result.SummaryUpdatesMissed[event.Type]++
}

// settle moves an allocation to a terminal state, tolerating a missing row.
//
// A missing row means the `registered` event aged out of the retention window
// before it was read. Failing here would wedge the batch over data the network
// no longer has, so the anomaly is counted and logged and indexing continues —
// the vault is already flagged degraded, so the incomplete list is reported
// rather than hidden.
func (idx *Indexer) settle(
	ctx context.Context,
	dbTx db.DBTransaction,
	event *Event,
	status data.VaultAllocationStatus,
	result *Result,
) error {
	if event.Amount == nil {
		return fmt.Errorf("%s event has no amount", event.Type)
	}

	settled, err := idx.models.Vault.SettleAllocation(ctx, dbTx,
		event.ContractID, event.Address, status, event.Ledger, event.LedgerClosedAt, event.EventID)
	if err != nil {
		return fmt.Errorf("settling the allocation: %w", err)
	}
	if !settled {
		log.Ctx(ctx).Warnf(
			"vault %s: %s event %s found no pending allocation for %s; "+
				"its registration is likely outside the RPC retention window",
			idx.contractID, event.Type, event.EventID, event.Address)
		result.Anomalies++
	}

	return nil
}

// Compile-time check that internal/stellar's client satisfies the narrower
// interface the indexer declares, so the two cannot drift apart silently.
var _ RPCClient = (stellar.RPCClient)(nil)
