package epochsmod_test

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/epochs/epochsmod"
	"github.com/NibiruChain/nibiru/v2/x/epochs/keeper"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

var boundary = time.Unix(1_800_000_000, 0).UTC()

// newEpochsChain seeds the daily and 30-minute schedules to roll over at
// boundary, a not yet started weekly schedule, and the x-mint contract, so
// the daily rollover mints through the contract callback.
func newEpochsChain(t testing.TB, contract bool) (*app.NibiruApp, sdk.Context) {
	t.Helper()
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	ctx = ctx.WithBlockHeight(77).WithBlockTime(boundary.Add(-time.Second))
	k := chain.EpochsKeeper
	k.SetWasmKeeper(&chain.WasmKeeper)
	for _, id := range []string{epochs.ThirtyMinuteEpochID, epochs.DayEpochID, epochs.WeekEpochID, epochs.MonthEpochID} {
		require.NoError(t, k.DeleteEpochInfo(ctx, id))
	}
	k.Epochs.Insert(ctx, epochs.DayEpochID, epochs.EpochInfo{
		Identifier:              epochs.DayEpochID,
		StartTime:               boundary.Add(-32 * 24 * time.Hour),
		Duration:                24 * time.Hour,
		CurrentEpoch:            32,
		CurrentEpochStartTime:   boundary.Add(-24 * time.Hour),
		CurrentEpochStartHeight: 50,
		EpochCountingStarted:    true,
	})
	k.Epochs.Insert(ctx, epochs.ThirtyMinuteEpochID, epochs.EpochInfo{
		Identifier:              epochs.ThirtyMinuteEpochID,
		StartTime:               time.Time{},
		Duration:                30 * time.Minute,
		CurrentEpoch:            1_500,
		CurrentEpochStartTime:   boundary.Add(-30 * time.Minute),
		CurrentEpochStartHeight: 70,
		EpochCountingStarted:    true,
	})
	k.Epochs.Insert(ctx, epochs.WeekEpochID, epochs.EpochInfo{
		Identifier:            epochs.WeekEpochID,
		StartTime:             boundary.Add(time.Hour),
		Duration:              7 * 24 * time.Hour,
		CurrentEpochStartTime: boundary.Add(time.Hour),
	})
	params := mint.DefaultParams()
	params.InflationEnabled = true
	params.HasInflationStarted = true
	chain.InflationKeeper.Params.Set(ctx, params)
	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	if contract {
		require.NoError(t, k.ActivateContract(ctx))
	}
	return chain, ctx.WithEventManager(sdk.NewEventManager())
}

func TestContractMatchesNativeLoop(t *testing.T) {
	native, nativeCtx := newEpochsChain(t, false)
	wasm, wasmCtx := newEpochsChain(t, true)
	addr, active := wasm.EpochsKeeper.ContractAddr(wasmCtx)
	require.True(t, active)
	_, active = native.EpochsKeeper.ContractAddr(nativeCtx)
	require.False(t, active)
	require.True(t, wasm.WasmKeeper.IsPinnedCode(wasmCtx, wasm.WasmKeeper.GetContractInfo(wasmCtx, addr).CodeID))
	require.Equal(t, native.EpochsKeeper.AllEpochInfos(nativeCtx), wasm.EpochsKeeper.AllEpochInfos(wasmCtx))
	// The contract owns the schedules; the module store keeps none.
	require.Empty(t, wasm.EpochsKeeper.Epochs.Iterate(wasmCtx, &collections.Range[string]{}).Keys())

	supply := func(chain *app.NibiruApp, ctx sdk.Context) string {
		return chain.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).String()
	}
	before := supply(wasm, wasmCtx)
	steps := []struct {
		at      time.Time
		due     bool
		changes bool
	}{
		// No deadline is stored until the first block after activation.
		{boundary.Add(-time.Second), true, false},
		{boundary, true, true}, // day and 30 min roll, mint pays
		{boundary.Add(time.Minute), false, false},
		{boundary.Add(time.Hour), true, true}, // week starts, 30 min rolls
		{boundary.Add(90 * time.Minute), true, true},
	}
	for i, step := range steps {
		height := int64(78 + i)
		n := nativeCtx.WithBlockTime(step.at).WithBlockHeight(height).WithEventManager(sdk.NewEventManager())
		w := wasmCtx.WithBlockTime(step.at).WithBlockHeight(height).WithEventManager(sdk.NewEventManager())
		require.Equal(t, step.due, wasm.EpochsKeeper.ContractDue(w, addr), "step %d", i)
		epochsmod.BeginBlocker(n, *native.EpochsKeeper)
		epochsmod.BeginBlocker(w, *wasm.EpochsKeeper)
		require.Equal(t, n.EventManager().Events(), w.EventManager().Events(), "step %d", i)
		require.Equal(t, step.changes, len(w.EventManager().Events()) > 0, "step %d", i)
		require.Equal(t, native.EpochsKeeper.AllEpochInfos(n), wasm.EpochsKeeper.AllEpochInfos(w), "step %d", i)
		require.Equal(t, supply(native, n), supply(wasm, w), "step %d", i)
	}
	require.NotEqual(t, before, supply(wasm, wasmCtx))

	q := keeper.NewQuerier(*wasm.EpochsKeeper)
	cur, err := q.CurrentEpoch(sdk.WrapSDKContext(wasmCtx), &epochs.QueryCurrentEpochRequest{Identifier: epochs.DayEpochID})
	require.NoError(t, err)
	require.EqualValues(t, 33, cur.CurrentEpoch)
	_, err = q.CurrentEpoch(sdk.WrapSDKContext(wasmCtx), &epochs.QueryCurrentEpochRequest{Identifier: "nope"})
	require.Error(t, err)
}

func TestContractActivationAndGenesisRestore(t *testing.T) {
	chain, ctx := newEpochsChain(t, false)
	want := chain.EpochsKeeper.AllEpochInfos(ctx)
	require.NoError(t, chain.EpochsKeeper.ActivateContract(ctx))
	addr, _ := chain.EpochsKeeper.ContractAddr(ctx)
	// Repeating the activation keeps the instance.
	require.NoError(t, chain.EpochsKeeper.ActivateContract(ctx))
	again, _ := chain.EpochsKeeper.ContractAddr(ctx)
	require.Equal(t, addr, again)
	require.Equal(t, want, chain.EpochsKeeper.AllEpochInfos(ctx))
	// The schedules travel in the Wasm genesis once the contract owns them.
	require.Empty(t, epochsmod.ExportGenesis(ctx, *chain.EpochsKeeper).Epochs)
	require.NoError(t, chain.EpochsKeeper.InitContract(ctx, false))

	// Module records next to an active contract cannot both be authoritative.
	cache, _ := ctx.CacheContext()
	chain.EpochsKeeper.Epochs.Insert(cache, "stale", epochs.EpochInfo{Identifier: "stale", Duration: time.Hour})
	require.ErrorContains(t, chain.EpochsKeeper.InitContract(cache, false), "differs from legacy state")

	// Without a registered instance, restart leaves the Go loop in charge.
	fresh, freshCtx := testapp.NewNibiruTestAppAndContext()
	fresh.EpochsKeeper.SetWasmKeeper(&fresh.WasmKeeper)
	require.NoError(t, fresh.EpochsKeeper.InitContract(freshCtx, false))
	_, active := fresh.EpochsKeeper.ContractAddr(freshCtx)
	require.False(t, active)
}

// Before activation, reads cost the same gas as without the adapter (D15).
func TestInactiveAdapterKeepsReadGas(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	gas := func(read func(sdk.Context)) uint64 {
		metered := ctx.WithGasMeter(sdk.NewGasMeter(1_000_000))
		read(metered)
		return metered.GasMeter().GasConsumed()
	}
	k := chain.EpochsKeeper
	base := gas(func(c sdk.Context) { _, _ = k.Epochs.Get(c, epochs.DayEpochID) })
	k.SetWasmKeeper(&chain.WasmKeeper)
	require.Equal(t, base, gas(func(c sdk.Context) { _, _ = k.GetEpochInfo(c, epochs.DayEpochID) }))
	require.Positive(t, base)
}

func TestContractDueFallsBackWhenKeyIsMissing(t *testing.T) {
	chain, ctx := newEpochsChain(t, true)
	k := chain.EpochsKeeper
	addr, _ := k.ContractAddr(ctx)
	run := func() {
		gas, err := k.RunContractEpochs(ctx, addr)
		require.NoError(t, err)
		require.Positive(t, gas)
		// Nothing is due, so the call only rewrites the deadline.
		require.Empty(t, ctx.EventManager().Events())
		require.False(t, k.ContractDue(ctx, addr))
	}
	require.True(t, k.ContractDue(ctx, addr))
	run()
	store := ctx.KVStore(chain.GetKey(wasmtypes.StoreKey))
	store.Delete(append(wasmtypes.GetContractStorePrefix(addr), "next_due_v1"...))
	require.True(t, k.ContractDue(ctx, addr))
	run()
}

func TestContractEpochReadErrorsInsteadOfPanicking(t *testing.T) {
	chain, ctx := newEpochsChain(t, true)
	k := chain.EpochsKeeper
	addr, _ := k.ContractAddr(ctx)
	day, err := k.GetEpochInfo(ctx, epochs.DayEpochID)
	require.NoError(t, err)
	require.Equal(t, epochs.DayEpochID, day.Identifier)
	store := ctx.KVStore(chain.GetKey(wasmtypes.StoreKey))
	key := append(wasmtypes.GetContractStorePrefix(addr), append([]byte{0, 6}, "epochsday"...)...)
	store.Set(key, []byte("not json"))
	_, err = k.GetEpochInfo(ctx, epochs.DayEpochID)
	require.ErrorContains(t, err, "decode x-epochs schedule")
	_, err = k.GetEpochInfo(ctx, "missing")
	require.ErrorContains(t, err, "not found")
}

// TestActivationOverFundedEmptyAccount: coins sent to x-epochs' predicted
// address before activation leave a plain account there. Activation still
// succeeds and keeps the account and its balance.
func TestActivationOverFundedEmptyAccount(t *testing.T) {
	chain, ctx := newEpochsChain(t, false)
	c := chain.EpochsKeeper.Contract()
	hash := sha256.Sum256(c.Code)
	addr := wasmkeeper.BuildContractAddressPredictable(hash[:], c.Creator, []byte(c.Label), nil)
	coins := sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 7_654_321))
	require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, addr, coins))
	before := chain.AccountKeeper.GetAccount(ctx, addr)

	require.NoError(t, chain.EpochsKeeper.ActivateContract(ctx))
	active, ok := chain.EpochsKeeper.ContractAddr(ctx)
	require.True(t, ok)
	require.Equal(t, addr, active)
	require.NotNil(t, chain.WasmKeeper.GetContractInfo(ctx, addr))
	require.Equal(t, coins, chain.BankKeeper.GetAllBalances(ctx, addr))
	require.Equal(t, before, chain.AccountKeeper.GetAccount(ctx, addr))
}
