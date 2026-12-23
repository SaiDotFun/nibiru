package keeper_test

import (
	"errors"
	"testing"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"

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
	failAt int
	calls  int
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

func BenchmarkDailyMint(b *testing.B) {
	chain, base := testapp.NewNibiruTestAppAndContextPreXConsensus()
	k := chain.InflationKeeper
	params := mint.DefaultParams()
	params.InflationEnabled = true
	params.HasInflationStarted = true
	k.Params.Set(base, params)
	active, _ := base.CacheContext()
	require.NoError(b, k.ActivateContract(active))
	for _, mode := range []struct {
		name string
		ctx  sdk.Context
	}{{"native", base}, {"contract", active}} {
		b.Run(mode.name, func(b *testing.B) {
			var total uint64
			for b.Loop() {
				ctx, _ := mode.ctx.CacheContext()
				if mode.name == "contract" {
					ctx = ctx.WithGasMeter(sdk.NewInfiniteGasMeter())
					if _, ok := k.ContractAddr(ctx); !ok {
						b.Fatal("missing registration")
					}
					gas, err := mintkeeper.RunContractEpoch(k.Hooks(), ctx, epochs.DayEpochID, 30)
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
