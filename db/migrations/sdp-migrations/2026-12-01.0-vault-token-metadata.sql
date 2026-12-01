-- +migrate Up

-- The token's own symbol and decimals, read via SEP-41 symbol()/decimals()
-- simulation (internal/vault.FetchTokenMetadata) — the same read-only path
-- the summary snapshot bootstrap uses, but run independently of it, once a
-- vault_state row exists and again on every later tick while either column
-- is still NULL (docs/VAULT_DESIGN.md §11).
--
-- Both start NULL on every row, including rows this migration finds already
-- populated: neither the contract's own config nor any event carries either
-- value, so there is nothing to backfill them from retroactively. A lookup
-- that fails, or a token whose decimals() reverts, leaves them NULL
-- indefinitely rather than inventing a value.
--
-- token_symbol is already-sanitised display text (control characters
-- stripped, capped at 32 characters — vault.NormalizeTokenSymbol), never the
-- raw, untrusted contract return value: SEP-41 places no limit or format on
-- what a token's symbol() returns.
ALTER TABLE vault_state
    ADD COLUMN token_symbol TEXT,
    ADD COLUMN token_decimals SMALLINT,
    ADD CONSTRAINT vault_state_token_symbol_length_check CHECK (
        token_symbol IS NULL OR char_length(token_symbol) <= 32
    ),
    ADD CONSTRAINT vault_state_token_decimals_range_check CHECK (
        token_decimals IS NULL OR token_decimals >= 0
    );

-- +migrate Down

ALTER TABLE vault_state
    DROP CONSTRAINT vault_state_token_decimals_range_check,
    DROP CONSTRAINT vault_state_token_symbol_length_check,
    DROP COLUMN token_decimals,
    DROP COLUMN token_symbol;
