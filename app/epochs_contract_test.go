package app_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// TestEpochsAndMintContractsMatchNative activates x-mint and x-epochs together,
// as one upgrade handler would, then runs five days of blocks through the full
// BeginBlocker. The daily rollover reaches mint through x-epochs and the
// adapter's hook replay; payouts, events and schedules must match the chain
// that keeps both native modules.
func TestEpochsAndMintContractsMatchNative(t *testing.T) {
	native, nativeCtx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	wasm, wasmCtx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	start := time.Unix(1_800_000_000, 0).UTC()
	nativeCtx = nativeCtx.WithBlockHeight(77).WithBlockTime(start)
	wasmCtx = wasmCtx.WithBlockHeight(77).WithBlockTime(start)
	seedMintBoundary(t, native, nativeCtx)
	seedMintBoundary(t, wasm, wasmCtx)
	// Each test app takes its genesis time from the clock; align the schedules.
	for _, epoch := range native.EpochsKeeper.AllEpochInfos(nativeCtx) {
		wasm.EpochsKeeper.Epochs.Insert(wasmCtx, epoch.Identifier, epoch)
	}

	// Until the integrator wires it in app/keepers.go.
	wasm.EpochsKeeper.SetWasmKeeper(&wasm.WasmKeeper)
	upgrade, commit := wasmCtx.CacheContext()
	require.NoError(t, wasm.InflationKeeper.ActivateContract(upgrade))
	require.NoError(t, wasm.EpochsKeeper.ActivateContract(upgrade))
	commit()
	_, active := wasm.EpochsKeeper.ContractAddr(wasmCtx)
	require.True(t, active)
	_, active = wasm.InflationKeeper.ContractAddr(wasmCtx)
	require.True(t, active)
	require.Equal(t, native.EpochsKeeper.AllEpochInfos(nativeCtx), wasm.EpochsKeeper.AllEpochInfos(wasmCtx))

	initial := mintBalances(t, wasm, wasmCtx)
	payouts := 0
	for i := 0; i < 5*24*2; i++ { // every 30 minutes for five days
		height := int64(78 + i)
		at := start.Add(time.Duration(i) * 30 * time.Minute)
		var events [2][]abci.Event
		for j, chain := range []struct {
			app *app.NibiruApp
			ctx sdk.Context
		}{{native, nativeCtx}, {wasm, wasmCtx}} {
			ctx := chain.ctx.WithBlockHeight(height).WithBlockTime(at)
			events[j] = chain.app.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()}).Events
		}
		require.Equal(t, events[0], events[1], "block %d", height)
		require.Equal(t, mintBalances(t, native, nativeCtx), mintBalances(t, wasm, wasmCtx), "block %d", height)
		require.Equal(t, native.EpochsKeeper.AllEpochInfos(nativeCtx), wasm.EpochsKeeper.AllEpochInfos(wasmCtx), "block %d", height)
		for _, event := range events[0] {
			if event.Type == mint.EventTypeInflation {
				payouts++
			}
		}
	}
	require.Equal(t, 5, payouts)
	require.NotEqual(t, initial, mintBalances(t, wasm, wasmCtx))
}
