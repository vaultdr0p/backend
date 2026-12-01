package vault

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/stellar-disbursement-platform-backend/internal/stellar"
)

// ---------------------------------------------------------------------------
// NormalizeTokenSymbol
// ---------------------------------------------------------------------------

func Test_NormalizeTokenSymbol(t *testing.T) {
	hostile := "USD" + string([]byte{0x00, 0x07, 0x1b}) + "C" + strings.Repeat("X", 100)

	testCases := []struct {
		name string
		raw  string
		want string
	}{
		{"an ordinary symbol passes through unchanged", "USDC", "USDC"},
		// Confirmed live on testnet 2026-12-01 against the native asset's
		// own SAC: symbol() returns "native", which SEP-41 attaches no
		// special meaning to. Mapped once, here.
		{`the native asset's "native" maps to XLM`, "native", "XLM"},
		{"control characters are stripped", "US\x07DC", "USDC"},
		{"a string longer than the cap is truncated", strings.Repeat("A", 100), strings.Repeat("A", maxTokenSymbolRunes)},
		{"a hostile symbol is both stripped and capped", hostile, "USDC" + strings.Repeat("X", maxTokenSymbolRunes-4)},
		{"all-control-character input normalises to empty", "\x00\x01\x02", ""},
		{"empty input stays empty", "", ""},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NormalizeTokenSymbol(tc.raw))
		})
	}
}

// ---------------------------------------------------------------------------
// FetchTokenMetadata
// ---------------------------------------------------------------------------

func Test_FetchTokenMetadata_readsBothFields(t *testing.T) {
	contract := defaultContract()
	contract.tokenSymbol = "USDC"
	contract.tokenDecimals = 6
	rpcClient := &fakeRPC{contract: contract}

	symbol, decimals := FetchTokenMetadata(context.Background(), rpcClient, tokenContractID)

	require.NotNil(t, symbol)
	assert.Equal(t, "USDC", *symbol)
	require.NotNil(t, decimals)
	assert.Equal(t, int32(6), *decimals)
}

func Test_FetchTokenMetadata_mapsNativeToXLM(t *testing.T) {
	contract := defaultContract()
	contract.tokenSymbol = "native"
	contract.tokenDecimals = 7
	rpcClient := &fakeRPC{contract: contract}

	symbol, decimals := FetchTokenMetadata(context.Background(), rpcClient, tokenContractID)

	require.NotNil(t, symbol)
	assert.Equal(t, "XLM", *symbol)
	require.NotNil(t, decimals)
	assert.Equal(t, int32(7), *decimals)
}

func Test_FetchTokenMetadata_sanitizesAHostileSymbol(t *testing.T) {
	contract := defaultContract()
	contract.tokenSymbol = "US\x00DC" + strings.Repeat("!", 100)
	rpcClient := &fakeRPC{contract: contract}

	symbol, _ := FetchTokenMetadata(context.Background(), rpcClient, tokenContractID)

	require.NotNil(t, symbol)
	assert.NotContains(t, *symbol, "\x00")
	assert.LessOrEqual(t, len([]rune(*symbol)), maxTokenSymbolRunes)
}

func Test_FetchTokenMetadata_aFailedReadLeavesThatFieldNil(t *testing.T) {
	contract := defaultContract()
	contract.failOn = map[string]*stellar.SimulationError{
		"symbol": stellar.NewSimulationError(errors.New("host error"), nil),
	}
	rpcClient := &fakeRPC{contract: contract}

	symbol, decimals := FetchTokenMetadata(context.Background(), rpcClient, tokenContractID)

	assert.Nil(t, symbol, "the failed read must not invent a value")
	require.NotNil(t, decimals, "decimals() is independent and still succeeds")
	assert.Equal(t, int32(contract.tokenDecimals), *decimals)
}

func Test_FetchTokenMetadata_rpcUnreachableLeavesBothNil(t *testing.T) {
	rpcClient := &fakeRPC{} // no contract: every simulation fails as RPC-unreachable

	symbol, decimals := FetchTokenMetadata(context.Background(), rpcClient, tokenContractID)

	assert.Nil(t, symbol)
	assert.Nil(t, decimals)
}

func Test_FetchTokenMetadata_aValueOfTheWrongTypeLeavesThatFieldNil(t *testing.T) {
	wrongU64 := xdr.Uint64(7)
	contract := defaultContract()
	contract.override = map[string]xdr.ScVal{
		"symbol":   {Type: xdr.ScValTypeScvU64, U64: &wrongU64},
		"decimals": stringScVal("not-a-number"),
	}
	rpcClient := &fakeRPC{contract: contract}

	symbol, decimals := FetchTokenMetadata(context.Background(), rpcClient, tokenContractID)

	assert.Nil(t, symbol)
	assert.Nil(t, decimals)
}
