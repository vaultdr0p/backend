package vault

import (
	"context"
	"strings"
	"unicode"

	"github.com/stellar/go-stellar-sdk/support/log"
)

// maxTokenSymbolRunes bounds how much of a token's self-reported symbol is
// ever stored or displayed. The token contract is untrusted (docs/VAULT_DESIGN.md
// §11, docs/THREAT_MODEL.md): SEP-41 places no limit on what symbol() returns,
// and nothing but this cap would.
const maxTokenSymbolRunes = 32

// nativeAssetSymbol is what the Stellar Asset Contract for the native asset
// reports from symbol() — confirmed live on testnet, 2026-12-01, against
// CDLZFC3SYJYDZT7K67VZ75HPJVIEUVNIXF47ZG2FB2RMQQVU2HHGCYSC. SEP-41 attaches
// no special meaning to the string "native"; it is simply what that one
// contract returns, so it is mapped to the ticker a reader actually
// recognises in this single documented place.
const nativeAssetSymbol = "native"

// NormalizeTokenSymbol turns a token contract's raw symbol() return value
// into text that is safe to store and display.
//
// Every token contract is untrusted: a malicious or merely careless one can
// return control characters or an unbounded string from symbol(), and
// nothing in SEP-41 stops it. This strips control characters and caps the
// result at maxTokenSymbolRunes before it is ever written to vault_state.
// Callers must still render the result as plain text, never as markup, and
// show the token's address alongside it wherever the distinction matters —
// this function makes the value safe to store and print, not safe to trust.
//
// An input that is all control characters, or empty, normalises to "": the
// caller treats that the same as a failed lookup (nil, not an invented
// value), since there is nothing left worth storing.
func NormalizeTokenSymbol(raw string) string {
	if raw == nativeAssetSymbol {
		return "XLM"
	}

	var b strings.Builder
	runes := 0
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		runes++
		if runes >= maxTokenSymbolRunes {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// FetchTokenMetadata reads a token's SEP-41 symbol() and decimals(), the same
// read-only simulation path the summary snapshot bootstrap uses
// (readOnlyEnvelope), but independently of it and of each other.
//
// Each of the two reads is best-effort: a token that cannot be read, or whose
// decimals() reverts, must never fail whatever the caller is doing alongside
// it (the vault overview must still be served). A failure, or a response of
// the wrong type, leaves that one field nil; the other is still attempted and
// returned if it succeeds. The two calls are also not required to land on
// the same ledger — unlike the vault's balance and totals, a token's symbol
// and decimals are not a snapshot of changing state, so there is nothing for
// them to be consistent with each other about.
func FetchTokenMetadata(ctx context.Context, rpcClient SnapshotRPCClient, tokenAddress string) (symbol *string, decimals *int32) {
	if value, err := (&snapshotRead{ctx: ctx, rpcClient: rpcClient}).call(tokenAddress, "symbol"); err != nil {
		log.Ctx(ctx).Warnf("vault token %s: reading symbol() failed: %v", tokenAddress, err)
	} else if raw, ok := value.GetStr(); !ok {
		log.Ctx(ctx).Warnf("vault token %s: symbol() returned %s, not a string", tokenAddress, value.Type)
	} else if normalized := NormalizeTokenSymbol(string(raw)); normalized != "" {
		symbol = &normalized
	}

	if value, err := (&snapshotRead{ctx: ctx, rpcClient: rpcClient}).call(tokenAddress, "decimals"); err != nil {
		log.Ctx(ctx).Warnf("vault token %s: reading decimals() failed: %v", tokenAddress, err)
	} else if raw, ok := value.GetU32(); !ok {
		log.Ctx(ctx).Warnf("vault token %s: decimals() returned %s, not a u32", tokenAddress, value.Type)
	} else {
		d := int32(raw)
		decimals = &d
	}

	return symbol, decimals
}
