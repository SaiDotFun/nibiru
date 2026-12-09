package upgrades_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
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
