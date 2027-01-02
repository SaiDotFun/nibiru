package keeper_test

import (
	"errors"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	mintkeeper "github.com/NibiruChain/nibiru/v2/x/mint/keeper"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// allocationFailure injects one error before the native keeper mutates state.
type allocationFailure struct {
	mint.BankKeeper
	mint.DistrKeeper
	exhaustGas bool
	failAt     int
	calls      int
}

func (k *allocationFailure) fail() error {
	k.calls++
	if k.calls == k.failAt {
		return errors.New("injected mint allocation failure")
	}
	return nil
}

func (k *allocationFailure) MintCoins(ctx sdk.Context, module string, amount sdk.Coins) error {
	if err := k.fail(); err != nil {
		return err
	}
	return k.BankKeeper.MintCoins(ctx, module, amount)
}

func (k *allocationFailure) SendCoinsFromModuleToModule(ctx sdk.Context, from, to string, amount sdk.Coins) error {
	if err := k.fail(); err != nil {
		return err
	}
	return k.BankKeeper.SendCoinsFromModuleToModule(ctx, from, to, amount)
}

func (k *allocationFailure) FundCommunityPool(ctx sdk.Context, amount sdk.Coins, from sdk.AccAddress) error {
	if err := k.fail(); err != nil {
		return err
	}
	return k.DistrKeeper.FundCommunityPool(ctx, amount, from)
}

func (k *allocationFailure) SendCoinsFromModuleToAccount(ctx sdk.Context, from string, to sdk.AccAddress, amount sdk.Coins) error {
	if k.exhaustGas {
		ctx.GasMeter().ConsumeGas(ctx.GasMeter().Limit(), "reserve transfer")
	}
	if err := k.fail(); err != nil {
		return err
	}
	return k.BankKeeper.SendCoinsFromModuleToAccount(ctx, from, to, amount)
}

func TestContractEpochAllocationFailureAtomicity(t *testing.T) {
	type balances struct {
		supply, mint, fee, community, strategic int64
	}
	for _, tc := range []struct {
		name   string
		failAt int
		delta  balances
	}{
		{"mint", 1, balances{}},
		{"fee collector", 2, balances{supply: 10, mint: 10}},
		{"community pool", 3, balances{supply: 10, mint: 7, fee: 3}},
		{"strategic reserve", 4, balances{supply: 10, mint: 4, fee: 3, community: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, base := testapp.NewNibiruTestAppAndContextPreXConsensus()
			denom := appconst.DENOM_UNIBI
			mintAddr := app.AccountKeeper.GetModuleAddress(mint.ModuleName)
			feeAddr := app.AccountKeeper.GetModuleAddress(authtypes.FeeCollectorName)
			root, err := app.SudoKeeper.GetRootAddr(base)
			require.NoError(t, err)
			require.NoError(t, app.BankKeeper.MintCoins(base, mint.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(denom, 5))))
			amount := func(ctx sdk.Context, addr sdk.AccAddress) int64 {
				return app.BankKeeper.GetBalance(ctx, addr, denom).Amount.Int64()
			}
			diff := func(ctx sdk.Context) balances {
				communityBefore := app.DistrKeeper.GetFeePoolCommunityCoins(base).AmountOf(denom)
				communityAfter := app.DistrKeeper.GetFeePoolCommunityCoins(ctx).AmountOf(denom)
				return balances{
					supply:    app.BankKeeper.GetSupply(ctx, denom).Amount.Sub(app.BankKeeper.GetSupply(base, denom).Amount).Int64(),
					mint:      amount(ctx, mintAddr) - amount(base, mintAddr),
					fee:       amount(ctx, feeAddr) - amount(base, feeAddr),
					community: communityAfter.Sub(communityBefore).TruncateInt64(),
					strategic: amount(ctx, root) - amount(base, root),
				}
			}

			legacy, _ := base.CacheContext()
			active, _ := base.CacheContext()
			for _, mode := range []struct {
				ctx    sdk.Context
				active bool
			}{{legacy, false}, {active, true}} {
				ctx := mode.ctx
				keepers := &allocationFailure{BankKeeper: app.BankKeeper, DistrKeeper: app.DistrKeeper, failAt: tc.failAt}
				k := mintkeeper.NewKeeper(app.AppCodec(), app.GetKey(mint.StoreKey), app.AccountKeeper, keepers, keepers, app.SudoKeeper, authtypes.FeeCollectorName, &app.WasmKeeper)
				params := mint.DefaultParams()
				params.InflationEnabled = true
				params.EpochsPerPeriod = 1
				params.PolynomialFactors = []sdkmath.LegacyDec{sdkmath.LegacyMustNewDecFromStr("0.0000105")}
				params.InflationDistribution = mint.InflationDistribution{
					StakingRewards:    sdkmath.LegacyMustNewDecFromStr("0.3"),
					CommunityPool:     sdkmath.LegacyMustNewDecFromStr("0.3"),
					StrategicReserves: sdkmath.LegacyMustNewDecFromStr("0.4"),
				}
				k.Params.Set(ctx, params)

				if mode.active {
					require.NoError(t, k.ActivateContract(ctx))
				}
				ctx = ctx.WithEventManager(sdk.NewEventManager())
				k.Hooks().AfterEpochEnd(ctx, epochs.DayEpochID, 4)

				require.Equal(t, tc.failAt, keepers.calls)
				if mode.active {
					require.Equal(t, balances{}, diff(ctx))
					require.Empty(t, ctx.EventManager().Events())
					state, err := k.ContractState(ctx)
					require.NoError(t, err)
					require.Zero(t, state.Period)
				} else {
					require.Equal(t, tc.delta, diff(ctx))
				}
				require.Zero(t, k.CurrentPeriod.Peek(ctx))
				for _, event := range ctx.EventManager().Events() {
					require.NotEqual(t, mint.EventTypeInflation, event.Type)
				}
			}
		})
	}
}

type meteredPool struct {
	mint.DistrKeeper
	cost uint64
}

func (p meteredPool) FundCommunityPool(ctx sdk.Context, amount sdk.Coins, from sdk.AccAddress) error {
	ctx.GasMeter().ConsumeGas(p.cost, "community pool accounting")
	return p.DistrKeeper.FundCommunityPool(ctx, amount, from)
}

func TestMintPoolAccountingGas(t *testing.T) {
	app, base := testapp.NewNibiruTestAppAndContextPreXConsensus()
	params := mint.DefaultParams()
	params.InflationEnabled = true
	app.InflationKeeper.Params.Set(base, params)
	require.NoError(t, app.InflationKeeper.ActivateContract(base))
	before := app.DistrKeeper.GetFeePoolCommunityCoins(base)
	harvest := func(cost uint64) (sdk.DecCoins, uint64) {
		t.Helper()
		ctx, _ := base.CacheContext()
		k := mintkeeper.NewKeeper(app.AppCodec(), app.GetKey(mint.StoreKey), app.AccountKeeper,
			app.BankKeeper, meteredPool{app.DistrKeeper, cost}, app.SudoKeeper, authtypes.FeeCollectorName, &app.WasmKeeper)
		gas, err := k.Harvest(ctx, 1, time.Hour, 24*time.Hour)
		require.NoError(t, err)
		return app.DistrKeeper.GetFeePoolCommunityCoins(ctx), gas
	}
	want, gas := harvest(0)
	require.True(t, want.AmountOf(appconst.DENOM_UNIBI).GT(before.AmountOf(appconst.DENOM_UNIBI)))
	got, meteredGas := harvest(3_000_000)
	require.Equal(t, want, got)
	require.Equal(t, gas, meteredGas)
}

func TestMintCallbackOutOfGasAtReserve(t *testing.T) {
	app, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	bank := &allocationFailure{BankKeeper: app.BankKeeper, exhaustGas: true}
	k := mintkeeper.NewKeeper(app.AppCodec(), app.GetKey(mint.StoreKey), app.AccountKeeper, bank, app.DistrKeeper, app.SudoKeeper, authtypes.FeeCollectorName, &app.WasmKeeper)
	params := mint.DefaultParams()
	params.InflationEnabled = true
	k.Params.Set(ctx, params)
	require.NoError(t, k.ActivateContract(ctx))
	supply := app.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI)
	pool := app.DistrKeeper.GetFeePoolCommunityCoins(ctx)
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	gas, err := mintkeeper.RunContractEpoch(k.Hooks(), ctx, epochs.DayEpochID, params.EpochsPerPeriod)
	require.ErrorContains(t, err, "exceeded gas limit")
	require.EqualValues(t, 3000000, gas)
	require.Equal(t, 2, bank.calls)
	require.Empty(t, ctx.EventManager().Events())
	require.Equal(t, supply, app.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI))
	require.Equal(t, pool, app.DistrKeeper.GetFeePoolCommunityCoins(ctx))
	state, err := k.ContractState(ctx)
	require.NoError(t, err)
	require.Zero(t, state.Period)
}

func TestHarvestCatchesUpAfterFailedTransfer(t *testing.T) {
	app, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	bank := &allocationFailure{BankKeeper: app.BankKeeper, failAt: 3}
	k := mintkeeper.NewKeeper(app.AppCodec(), app.GetKey(mint.StoreKey), app.AccountKeeper, bank, app.DistrKeeper, app.SudoKeeper, authtypes.FeeCollectorName, &app.WasmKeeper)
	params := mint.DefaultParams()
	params.InflationEnabled = true
	// 24,000 unibi per day, split into three amounts divisible by 24.
	params.PolynomialFactors = []sdkmath.LegacyDec{sdkmath.LegacyMustNewDecFromStr("0.72")}
	params.InflationDistribution = mint.InflationDistribution{
		StakingRewards:    sdkmath.LegacyMustNewDecFromStr("0.3"),
		CommunityPool:     sdkmath.LegacyMustNewDecFromStr("0.3"),
		StrategicReserves: sdkmath.LegacyMustNewDecFromStr("0.4"),
	}
	k.Params.Set(ctx, params)
	require.NoError(t, k.ActivateContract(ctx))
	supply := func() sdkmath.Int { return app.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount }
	before := supply()
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	_, err := k.Harvest(ctx, 1, time.Hour, 24*time.Hour)
	require.ErrorContains(t, err, "injected mint allocation failure")
	require.Empty(t, ctx.EventManager().Events())
	require.Equal(t, before, supply())
	_, err = k.Harvest(ctx, 1, 2*time.Hour, 24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, before.AddRaw(2000), supply())
	k.Hooks().AfterEpochEnd(ctx, epochs.DayEpochID, 1)
	require.Equal(t, before.AddRaw(24000), supply())
}

func TestFailedCloseRemainderPaysOnNextDay(t *testing.T) {
	app, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	// Each payment makes three bank calls. The reserve transfer of the day 1
	// close fails.
	bank := &allocationFailure{BankKeeper: app.BankKeeper, failAt: 6}
	k := mintkeeper.NewKeeper(app.AppCodec(), app.GetKey(mint.StoreKey), app.AccountKeeper, bank, app.DistrKeeper, app.SudoKeeper, authtypes.FeeCollectorName, &app.WasmKeeper)
	params := mint.DefaultParams()
	params.InflationEnabled = true
	// 24,000 unibi per day, split into three amounts divisible by 24.
	params.PolynomialFactors = []sdkmath.LegacyDec{sdkmath.LegacyMustNewDecFromStr("0.72")}
	params.InflationDistribution = mint.InflationDistribution{
		StakingRewards:    sdkmath.LegacyMustNewDecFromStr("0.3"),
		CommunityPool:     sdkmath.LegacyMustNewDecFromStr("0.3"),
		StrategicReserves: sdkmath.LegacyMustNewDecFromStr("0.4"),
	}
	k.Params.Set(ctx, params)
	require.NoError(t, k.ActivateContract(ctx))
	supply := func() sdkmath.Int { return app.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount }
	before := supply()
	_, err := k.Harvest(ctx, 1, time.Hour, 24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, before.AddRaw(1000), supply())
	_, err = mintkeeper.RunContractEpoch(k.Hooks(), ctx, epochs.DayEpochID, 1)
	require.ErrorContains(t, err, "injected mint allocation failure")
	require.Equal(t, before.AddRaw(1000), supply())
	// The first call of day 2 closes day 1 and pays its own first hour.
	_, err = k.Harvest(ctx, 2, time.Hour, 24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, before.AddRaw(24000+1000), supply())
	k.Hooks().AfterEpochEnd(ctx, epochs.DayEpochID, 2)
	require.Equal(t, before.AddRaw(2*24000), supply())
	require.True(t, app.BankKeeper.GetBalance(ctx, app.AccountKeeper.GetModuleAddress(mint.ModuleName), appconst.DENOM_UNIBI).IsZero())
}

func TestLateClosesResumeWithinGas(t *testing.T) {
	app, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	k := app.InflationKeeper
	params := mint.DefaultParams()
	params.InflationEnabled = true
	// 24,000 unibi per day, split into three amounts divisible by 24.
	params.PolynomialFactors = []sdkmath.LegacyDec{sdkmath.LegacyMustNewDecFromStr("0.72")}
	params.InflationDistribution = mint.InflationDistribution{
		StakingRewards:    sdkmath.LegacyMustNewDecFromStr("0.3"),
		CommunityPool:     sdkmath.LegacyMustNewDecFromStr("0.3"),
		StrategicReserves: sdkmath.LegacyMustNewDecFromStr("0.4"),
	}
	k.Params.Set(ctx, params)
	require.NoError(t, k.ActivateContract(ctx))
	supply := func() sdkmath.Int { return app.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount }
	before := supply()
	_, err := k.Harvest(ctx, 1, time.Hour, 24*time.Hour)
	require.NoError(t, err)
	// Days 1 to 19 never close. Each call closes at most seven of them.
	for _, issued := range []int64{7 * 24000, 14 * 24000, 19*24000 + 1000} {
		gas, err := k.Harvest(ctx, 20, time.Hour, 24*time.Hour)
		require.NoError(t, err)
		require.Less(t, gas, uint64(3000000))
		require.Equal(t, before.AddRaw(issued), supply())
	}
	_, err = k.Harvest(ctx, 20, 2*time.Hour, 24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, before.AddRaw(19*24000+2000), supply())
}

func BenchmarkDailyMint(b *testing.B) {
	chain, base := testapp.NewNibiruTestAppAndContextPreXConsensus()
	k := chain.InflationKeeper
	params := mint.DefaultParams()
	params.InflationEnabled = true
	params.HasInflationStarted = true
	k.Params.Set(base, params)
	active, _ := base.CacheContext()
	require.NoError(b, k.ActivateContract(active))
	midDay, _ := active.CacheContext()
	_, err := k.Harvest(midDay, 30, time.Hour, 24*time.Hour)
	require.NoError(b, err)
	for _, mode := range []struct {
		name string
		ctx  sdk.Context
	}{{"native", base}, {"contract", active}, {"harvest", midDay}} {
		b.Run(mode.name, func(b *testing.B) {
			var total uint64
			for b.Loop() {
				ctx, _ := mode.ctx.CacheContext()
				if mode.name != "native" {
					ctx = ctx.WithGasMeter(sdk.NewInfiniteGasMeter())
					if _, ok := k.ContractAddr(ctx); !ok {
						b.Fatal("missing registration")
					}
					var gas uint64
					var err error
					if mode.name == "harvest" {
						gas, err = k.Harvest(ctx, 30, 2*time.Hour, 24*time.Hour)
					} else {
						gas, err = mintkeeper.RunContractEpoch(k.Hooks(), ctx, epochs.DayEpochID, 30)
					}
					if err != nil {
						b.Fatal(err)
					}
					total += gas + ctx.GasMeter().GasConsumed()
				} else {
					ctx = ctx.WithGasMeter(sdk.NewInfiniteGasMeter())
					k.Hooks().AfterEpochEnd(ctx, epochs.DayEpochID, 30)
					total += ctx.GasMeter().GasConsumed()
				}
				events := ctx.EventManager().Events()
				if len(events) == 0 || events[len(events)-1].Type != mint.EventTypeInflation {
					b.Fatal("missing issuance")
				}
			}
			b.ReportMetric(float64(total)/float64(b.N), "gas/op")
		})
	}
}
