package keeper_test

import (
	"errors"
	"testing"

	sdkmath "cosmossdk.io/math"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	mintkeeper "github.com/NibiruChain/nibiru/v2/x/mint/keeper"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

type epochRuntime struct {
	t              *testing.T
	expectContract sdk.AccAddress
	plan           []byte
	result         []byte
	executeError   error
	executions     int
}

func (r *epochRuntime) QueryRaw(sdk.Context, sdk.AccAddress, []byte) []byte {
	r.t.Fatal("daily mint planning must use the contract")
	return nil
}

func (r *epochRuntime) QuerySmart(sdk.Context, sdk.AccAddress, []byte) ([]byte, error) {
	r.t.Fatal("daily mint query must be bounded")
	return nil, nil
}

func (r *epochRuntime) QuerySmartBounded(_ sdk.Context, addr sdk.AccAddress, query []byte, limit uint64) ([]byte, uint64, error) {
	require.Equal(r.t, r.expectContract, addr)
	require.JSONEq(r.t, `{"plan_epoch":{"epoch_identifier":"day"}}`, string(query))
	require.Positive(r.t, limit)
	return r.plan, 1, nil
}

func (r *epochRuntime) Execute(ctx sdk.Context, addr, caller sdk.AccAddress, msg []byte, coins sdk.Coins) ([]byte, error) {
	r.executions++
	require.Equal(r.t, r.expectContract, addr)
	require.Equal(r.t, mintkeeper.ContractSender(), caller)
	require.Empty(r.t, coins)
	require.Positive(r.t, ctx.GasMeter().Limit())
	require.JSONEq(r.t, `{"complete_epoch":{"epoch_identifier":"day","epoch_number":"4","allocation_succeeded":true}}`, string(msg))
	ctx.EventManager().EmitEvent(sdk.NewEvent("internal-execute"))
	return r.result, r.executeError
}

func TestContractEpochCompletion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		plan        string
		result      string
		completeErr error
		expected    int64
		expectEvent bool
	}{
		{
			name:     "allocation",
			plan:     `{"allocate":{"provision":"10.5","amount":"10","staking_rewards":"3","community_pool":"3"}}`,
			result:   `{"provision":"10.5","amount":"10","epoch_number":"4"}`,
			expected: 10, expectEvent: true,
		},
		{
			name:        "zero after truncation",
			plan:        `{"allocate":{"provision":"0.5","amount":"0","staking_rewards":"0","community_pool":"0"}}`,
			result:      `{"provision":"0.5","amount":"0","epoch_number":"4"}`,
			expectEvent: true,
		},
		{
			name:        "failed completion discards allocations",
			plan:        `{"allocate":{"provision":"10.5","amount":"10","staking_rewards":"3","community_pool":"3"}}`,
			completeErr: errors.New("contract execution failed"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
			addr := make(sdk.AccAddress, wasmtypes.ContractAddrLen)
			runtime := &epochRuntime{t: t, expectContract: addr, plan: []byte(tc.plan), result: []byte(tc.result), executeError: tc.completeErr}
			app.InflationKeeper.BindWasm(runtime)
			ctx.KVStore(app.GetKey(mint.StoreKey)).Set([]byte{3}, addr)
			before := app.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount
			ctx = ctx.WithEventManager(sdk.NewEventManager())

			app.EpochsKeeper.AfterEpochEnd(ctx, epochs.DayEpochID, 4)

			after := app.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount
			require.Equal(t, tc.expected, after.Sub(before).Int64())
			require.Equal(t, 1, runtime.executions)
			var emitted bool
			for _, event := range ctx.EventManager().Events() {
				require.NotEqual(t, "internal-execute", event.Type)
				emitted = emitted || event.Type == mint.EventTypeInflation
			}
			require.Equal(t, tc.expectEvent, emitted)
		})
	}
}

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

func TestContractEpochAllocationFailureParity(t *testing.T) {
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
				k := mintkeeper.NewKeeper(app.AppCodec(), app.GetKey(mint.StoreKey), app.AccountKeeper, keepers, keepers, app.SudoKeeper, authtypes.FeeCollectorName)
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

				addr := make(sdk.AccAddress, wasmtypes.ContractAddrLen)
				runtime := &epochRuntime{
					t: t, expectContract: addr,
					plan: []byte(`{"allocate":{"provision":"10.5","amount":"10","staking_rewards":"3","community_pool":"3"}}`),
				}
				if mode.active {
					k.BindWasm(runtime)
					ctx.KVStore(app.GetKey(mint.StoreKey)).Set([]byte{3}, addr)
				}
				k.Hooks().AfterEpochEnd(ctx, epochs.DayEpochID, 4)

				require.Equal(t, tc.failAt, keepers.calls)
				require.Equal(t, tc.delta, diff(ctx))
				require.Zero(t, runtime.executions)
				require.Zero(t, k.CurrentPeriod.Peek(ctx))
				for _, event := range ctx.EventManager().Events() {
					require.NotEqual(t, mint.EventTypeInflation, event.Type)
				}
			}
			require.Equal(t, legacy.EventManager().Events(), active.EventManager().Events())
			if tc.failAt > 1 {
				require.NotEmpty(t, active.EventManager().Events())
			}
		})
	}
}
