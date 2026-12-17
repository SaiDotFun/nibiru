package keeper_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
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
