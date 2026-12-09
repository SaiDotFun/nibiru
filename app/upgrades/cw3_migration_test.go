package upgrades_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

func TestCW3FlexMultisigMigration(t *testing.T) {
	deps := evmtest.NewTestDeps()
	wasm := wasmkeeper.NewDefaultPermissionKeeper(deps.App.WasmKeeper)
	owner := deps.Sender.NibiruAddr
	voter2 := evmtest.NewEthPrivAcc().NibiruAddr
	voter3 := evmtest.NewEthPrivAcc().NibiruAddr
	votingPeriod := uint64(60)

	group := instantiateCW4Group(
		t, deps, storeWasmArtifact(t, deps, artifactCW4Group), owner, owner,
		[]cw4Member{
			{Addr: owner.String(), Weight: 1},
			{Addr: voter2.String(), Weight: 1},
			{Addr: voter3.String(), Weight: 1},
		}, "CW3 migration group",
	)
	contract := instantiateCW3FlexMultisig(
		t, deps, storeWasmArtifact(t, deps, artifactCW3FlexMultisig),
		owner, owner, group, 2, votingPeriod, "CW3 1.0.1",
	)
	newCodeID := storeWasmArtifact(t, deps, "cw3_flex_multisig_v2_1_0.wasm.gz")
	require.NoError(t, wasm.UpdateContractAdmin(deps.Ctx(), contract, owner, contract))
	deps.SetCtx(deps.Ctx().WithBlockHeight(deps.Ctx().BlockHeight() + 1))

	execute := func(sender sdk.AccAddress, action string, payload map[string]any) error {
		ctx, commit := deps.Ctx().CacheContext()
		if _, err := wasm.Execute(ctx, contract, sender, mustJSON(t, map[string]any{action: payload}), nil); err != nil {
			return err
		}
		commit()
		return nil
	}
	vote := func(voter sdk.AccAddress, id uint64, choice string) error {
		return execute(voter, "vote", map[string]any{"proposal_id": id, "vote": choice})
	}
	requireStatus := func(id uint64, expected string) {
		t.Helper()
		msg := mustJSON(t, map[string]any{"proposal": map[string]any{"proposal_id": id}})
		result, err := deps.App.WasmKeeper.QuerySmart(deps.Ctx(), contract, msg)
		require.NoError(t, err)
		var proposal struct {
			Status string `json:"status"`
		}
		require.NoError(t, json.Unmarshal(result, &proposal))
		require.Equal(t, expected, proposal.Status)
	}

	oldConfig, err := deps.App.WasmKeeper.QuerySmart(deps.Ctx(), contract, []byte(`{"config":{}}`))
	require.NoError(t, err)

	require.NoError(t, execute(owner, "propose", map[string]any{
		"title": "Old passed proposal", "description": "Retire after migration", "msgs": []any{},
	}))
	require.NoError(t, vote(voter2, 1, "yes"))
	deps.SetCtx(deps.Ctx().WithBlockTime(deps.Ctx().BlockTime().Add(time.Duration(votingPeriod+1) * time.Second)))
	requireStatus(1, "passed")
	require.ErrorContains(t, vote(voter3, 1, "no"), "expired")

	require.NoError(t, execute(owner, "propose", map[string]any{
		"title": "Migrate CW3", "description": "Set no threshold to 2",
		"msgs": []any{map[string]any{"wasm": map[string]any{"migrate": map[string]any{
			"contract_addr": contract.String(),
			"new_code_id":   newCodeID,
			"msg":           []byte(`{"reject_threshold":2}`),
		}}}},
	}))
	require.NoError(t, vote(voter2, 2, "yes"))
	require.NoError(t, execute(owner, "execute", map[string]any{"proposal_id": 2}))
	info := deps.App.WasmKeeper.GetContractInfo(deps.Ctx(), contract)
	require.NotNil(t, info)
	require.Equal(t, newCodeID, info.CodeID)
	require.Equal(t, contract.String(), info.Admin)
	config, err := deps.App.WasmKeeper.QuerySmart(deps.Ctx(), contract, []byte(`{"config":{}}`))
	require.NoError(t, err)
	require.Equal(t, oldConfig, config)
	threshold, err := deps.App.WasmKeeper.QuerySmart(deps.Ctx(), contract, []byte(`{"reject_threshold":{}}`))
	require.NoError(t, err)
	require.JSONEq(t, "2", string(threshold))
	requireStatus(2, "executed")

	require.NoError(t, vote(voter3, 1, "no"))
	requireStatus(1, "passed")
	require.NoError(t, vote(owner, 1, "no"))
	requireStatus(1, "rejected")
	requireEventWithAttrs(t, deps.Ctx().EventManager().Events(), "wasm", map[string]string{
		"action": "vote", "previous_vote": "yes", "rejected_by": "no_threshold",
		"yes_weight": "1", "no_weight": "2",
	})
	require.ErrorContains(t, execute(owner, "execute", map[string]any{"proposal_id": 1}), "Proposal must have passed")
}

func TestCW3RejectionSurvivesAnOutOfGasRefundClaim(t *testing.T) {
	deps := evmtest.NewTestDeps()
	wasm := wasmkeeper.NewDefaultPermissionKeeper(deps.App.WasmKeeper)
	owner := deps.Sender.NibiruAddr
	voter := evmtest.NewEthPrivAcc().NibiruAddr
	deposit := sdk.NewInt64Coin("unibi", 1000)
	group := instantiateCW4Group(t, deps, storeWasmArtifact(t, deps, artifactCW4Group), owner, owner,
		[]cw4Member{{Addr: owner.String(), Weight: 1}, {Addr: voter.String(), Weight: 1}}, "refund group")
	codeID := storeWasmArtifact(t, deps, "cw3_flex_multisig_v2_1_0.wasm.gz")
	contract, _, err := wasm.Instantiate(deps.Ctx(), codeID, owner, owner, mustJSON(t, map[string]any{
		"group_addr":        group.String(),
		"threshold":         map[string]any{"absolute_count": map[string]any{"weight": 2}},
		"max_voting_period": map[string]any{"time": 60},
		"proposal_deposit": map[string]any{
			"denom":  map[string]any{"native": deposit.Denom},
			"amount": deposit.Amount.String(), "refund_failed_proposals": true,
		},
	}), "refund CW3", nil)
	require.NoError(t, err)
	deps.SetCtx(deps.Ctx().WithBlockHeight(deps.Ctx().BlockHeight() + 1))
	require.NoError(t, testapp.FundAccount(deps.App.BankKeeper, deps.Ctx(), owner, sdk.NewCoins(deposit)))
	_, err = wasm.Execute(deps.Ctx(), contract, owner, []byte(`{"propose":{"title":"Test","description":"","msgs":[]}}`), sdk.NewCoins(deposit))
	require.NoError(t, err)
	_, err = wasm.Execute(deps.Ctx(), contract, voter, []byte(`{"vote":{"proposal_id":1,"vote":"yes"}}`), nil)
	require.NoError(t, err)
	deps.SetCtx(deps.Ctx().WithBlockTime(deps.Ctx().BlockTime().Add(time.Minute)))
	_, err = wasm.Execute(deps.Ctx(), contract, voter, []byte(`{"vote":{"proposal_id":1,"vote":"no"}}`), nil)
	require.NoError(t, err)
	require.Equal(t, deposit, deps.App.BankKeeper.GetBalance(deps.Ctx(), contract, deposit.Denom))

	claim := []byte(`{"claim_refund":{"proposal_id":1}}`)
	// Calibrate the gas for a real claim in a cache that is never committed.
	probe, _ := deps.Ctx().CacheContext()
	probe = probe.WithGasMeter(storetypes.NewInfiniteGasMeter())
	_, err = wasm.Execute(probe, contract, voter, claim, nil)
	require.NoError(t, err)
	require.Greater(t, probe.GasMeter().GasConsumed(), uint64(1))

	exhausted, _ := deps.Ctx().CacheContext()
	exhausted = exhausted.WithGasMeter(storetypes.NewGasMeter(probe.GasMeter().GasConsumed() - 1))
	require.Panics(t, func() {
		_, _ = wasm.Execute(exhausted, contract, voter, claim, nil)
	})
	require.True(t, exhausted.GasMeter().IsOutOfGas())
	require.Equal(t, deposit, deps.App.BankKeeper.GetBalance(deps.Ctx(), contract, deposit.Denom))
	proposal, err := deps.App.WasmKeeper.QuerySmart(deps.Ctx(), contract, []byte(`{"proposal":{"proposal_id":1}}`))
	require.NoError(t, err)
	require.Contains(t, string(proposal), `"status":"rejected"`)

	before := deps.App.BankKeeper.GetBalance(deps.Ctx(), owner, deposit.Denom)
	_, err = wasm.Execute(deps.Ctx(), contract, voter, claim, nil)
	require.NoError(t, err)
	require.Equal(t, before.Add(deposit), deps.App.BankKeeper.GetBalance(deps.Ctx(), owner, deposit.Denom))
	_, err = wasm.Execute(deps.Ctx(), contract, voter, claim, nil)
	require.ErrorContains(t, err, "No pending refund")
}
