package upgrades_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func TestCW3FlexMultisigMigration(t *testing.T) {
	deps := evmtest.NewTestDeps()
	deps.SetCtx(deps.Ctx().WithChainID(appconst.SDK_CHAIN_ID_MAINNET))
	wasm := wasmkeeper.NewDefaultPermissionKeeper(deps.App.WasmKeeper)
	owner := deps.Sender.NibiruAddr
	deployer := evmtest.NewEthPrivAcc().NibiruAddr
	voter2 := evmtest.NewEthPrivAcc().NibiruAddr
	voter3 := evmtest.NewEthPrivAcc().NibiruAddr
	votingPeriod := uint64(60)

	// Bootstrap the deployed contracts on the guarded chain, then transfer
	// sudo root to Treasury as on Cataclysm.
	deps.App.SudoKeeper.Sudoers.Set(deps.Ctx(), sudo.Sudoers{
		Root:  owner.String(),
		Roles: []sudo.RoleMembers{{Role: sudo.RoleWasmDeployer, Members: []string{deployer.String()}}},
	})
	groupCodeID := storeWasmArtifact(t, deps, artifactCW4Group)
	oldCodeID := storeWasmArtifact(t, deps, artifactCW3FlexMultisig)
	opsMembers := []cw4Member{
		{Addr: owner.String(), Weight: 1},
		{Addr: voter2.String(), Weight: 1},
		{Addr: voter3.String(), Weight: 1},
	}
	treasuryMembers := append([]cw4Member(nil), opsMembers...)
	for range 4 {
		treasuryMembers = append(treasuryMembers, cw4Member{Addr: evmtest.NewEthPrivAcc().NibiruAddr.String(), Weight: 1})
	}
	opsGroup := instantiateCW4Group(t, deps, groupCodeID, owner, owner, opsMembers, "UD Ops CW4")
	treasuryGroup := instantiateCW4Group(t, deps, groupCodeID, owner, owner, treasuryMembers, "Treasury CW4")
	ops := instantiateCW3FlexMultisig(t, deps, oldCodeID, owner, owner, opsGroup, 2, votingPeriod, "UD Ops CW3")
	treasury := instantiateCW3FlexMultisig(t, deps, oldCodeID, owner, owner, treasuryGroup, 3, votingPeriod, "Treasury CW3")
	for _, contract := range []sdk.AccAddress{ops, treasury} {
		require.NoError(t, wasm.UpdateContractAdmin(deps.Ctx(), contract, owner, contract))
	}
	_, err := deps.App.SudoKeeper.ChangeRoot(deps.Ctx(), &sudo.MsgChangeRoot{Sender: owner.String(), NewRoot: treasury.String()})
	require.NoError(t, err)
	initialSudoers, err := deps.App.SudoKeeper.Sudoers.Get(deps.Ctx())
	require.NoError(t, err)
	deps.SetCtx(deps.Ctx().WithBlockHeight(deps.Ctx().BlockHeight() + 1))

	execute := func(contract, sender sdk.AccAddress, action string, payload map[string]any) error {
		ctx, commit := deps.Ctx().CacheContext()
		if _, err := wasm.Execute(ctx, contract, sender, mustJSON(t, map[string]any{action: payload}), nil); err != nil {
			return err
		}
		commit()
		return nil
	}
	vote := func(contract, voter sdk.AccAddress, id uint64, choice string) error {
		return execute(contract, voter, "vote", map[string]any{"proposal_id": id, "vote": choice})
	}
	query := func(contract sdk.AccAddress, msg string) []byte {
		t.Helper()
		result, err := deps.App.WasmKeeper.QuerySmart(deps.Ctx(), contract, []byte(msg))
		require.NoError(t, err)
		return result
	}
	requireStatus := func(contract sdk.AccAddress, id uint64, expected string) {
		t.Helper()
		msg := mustJSON(t, map[string]any{"proposal": map[string]any{"proposal_id": id}})
		var proposal struct {
			Status string `json:"status"`
		}
		require.NoError(t, json.Unmarshal(query(contract, string(msg)), &proposal))
		require.Equal(t, expected, proposal.Status)
	}
	propose := func(contract sdk.AccAddress, title string, msgs ...map[string]any) {
		t.Helper()
		if msgs == nil {
			msgs = []map[string]any{}
		}
		require.NoError(t, execute(contract, owner, "propose", map[string]any{
			"title": title, "description": title, "msgs": msgs,
		}))
	}
	passTreasuryProposal := func(id uint64, title string, msgs ...map[string]any) {
		t.Helper()
		propose(treasury, title, msgs...)
		require.NoError(t, vote(treasury, voter2, id, "yes"))
		require.NoError(t, vote(treasury, voter3, id, "yes"))
	}
	stargate := func(msg sdk.Msg) map[string]any {
		t.Helper()
		encoded, err := codectypes.NewAnyWithValue(msg)
		require.NoError(t, err)
		return map[string]any{"stargate": map[string]any{"type_url": encoded.TypeUrl, "value": encoded.Value}}
	}
	runProposal := func(contract sdk.AccAddress, id uint64) error {
		return execute(contract, owner, "execute", map[string]any{"proposal_id": id})
	}
	canDeploy := func(actor sdk.AccAddress) error {
		return deps.App.SudoKeeper.CheckPermissions(actor, deps.Ctx(), sudo.RoleWasmDeployer)
	}

	oldOpsConfig := query(ops, `{"config":{}}`)
	oldTreasuryConfig := query(treasury, `{"config":{}}`)
	propose(ops, "Old passed proposal")
	require.NoError(t, vote(ops, voter2, 1, "yes"))
	deps.SetCtx(deps.Ctx().WithBlockTime(deps.Ctx().BlockTime().Add(time.Duration(votingPeriod+1) * time.Second)))
	requireStatus(ops, 1, "passed")
	require.ErrorContains(t, vote(ops, voter3, 1, "no"), "expired")

	// An existing deployer uploads directly. The legacy CW3 cannot store the
	// full artifact in a proposal. Only the two CW3s can use the new code.
	bytecode, err := os.ReadFile(filepath.Join(artifactDir, "cw3_flex_multisig_v2_1_0.wasm.gz"))
	require.NoError(t, err)
	access := wasmtypes.AccessTypeAnyOfAddresses.With(treasury, ops)
	msgServer := wasmkeeper.NewMsgServerImpl(&deps.App.WasmKeeper)
	storeCode := &wasmtypes.MsgStoreCode{Sender: owner.String(), WASMByteCode: bytecode, InstantiatePermission: &access}
	_, err = msgServer.StoreCode(sdk.WrapSDKContext(deps.Ctx()), storeCode)
	require.ErrorContains(t, err, "Wasm code upload")
	storeCode.Sender = deployer.String()
	stored, err := msgServer.StoreCode(sdk.WrapSDKContext(deps.Ctx()), storeCode)
	require.NoError(t, err)
	newCodeID := stored.CodeID
	require.NotZero(t, newCodeID)
	code := deps.App.WasmKeeper.GetCodeInfo(deps.Ctx(), newCodeID)
	require.NotNil(t, code)
	require.Equal(t, deployer.String(), code.Creator)
	require.Equal(t, access, code.InstantiateConfig)

	migrate := func(contract sdk.AccAddress, threshold uint64) map[string]any {
		return map[string]any{"wasm": map[string]any{"migrate": map[string]any{
			"contract_addr": contract.String(),
			"new_code_id":   newCodeID,
			"msg":           mustJSON(t, map[string]any{"reject_threshold": threshold}),
		}}}
	}

	// Proposal 2 on UD Ops passes, but is blocked by the guard when executed alone.
	propose(ops, "Migrate UD Ops", migrate(ops, 2))
	require.NoError(t, vote(ops, voter2, 2, "yes"))
	require.ErrorIs(t, canDeploy(ops), sudo.ErrUnauthorized)
	require.ErrorContains(t, runProposal(ops, 2), "Wasm contract migration")
	require.Equal(t, oldCodeID, deps.App.WasmKeeper.GetContractInfo(deps.Ctx(), ops).CodeID)
	requireStatus(ops, 2, "passed")

	migrationBatch := func(opsProposalID uint64) []map[string]any {
		return []map[string]any{
			migrate(treasury, 3),
			stargate(&sudo.MsgUpdateRoleMembers{Sender: treasury.String(), Role: sudo.RoleWasmDeployer, Add: []string{ops.String()}}),
			{"wasm": map[string]any{"execute": map[string]any{
				"contract_addr": ops.String(), "funds": []any{},
				"msg": mustJSON(t, map[string]any{"execute": map[string]any{"proposal_id": opsProposalID}}),
			}}},
			stargate(&sudo.MsgUpdateRoleMembers{Sender: treasury.String(), Role: sudo.RoleWasmDeployer, Remove: []string{ops.String()}}),
		}
	}

	// The zero threshold fails inside the UD Ops migration, after the grant.
	propose(ops, "Migrate UD Ops with invalid threshold", migrate(ops, 0))
	require.NoError(t, vote(ops, voter2, 3, "yes"))
	requireStatus(ops, 3, "passed")
	passTreasuryProposal(1, "Migrate with invalid UD Ops threshold", migrationBatch(3)...)
	requireStatus(treasury, 1, "passed")
	require.ErrorContains(t, runProposal(treasury, 1), "Required weight cannot be zero")
	for _, contract := range []sdk.AccAddress{treasury, ops} {
		info := deps.App.WasmKeeper.GetContractInfo(deps.Ctx(), contract)
		require.NotNil(t, info)
		require.Equal(t, oldCodeID, info.CodeID)
	}
	requireStatus(treasury, 1, "passed")
	requireStatus(ops, 3, "passed")
	rolledBackSudoers, err := deps.App.SudoKeeper.Sudoers.Get(deps.Ctx())
	require.NoError(t, err)
	require.Equal(t, initialSudoers, rolledBackSudoers)

	// The batch with a valid threshold migrates both contracts and revokes the grant.
	passTreasuryProposal(2, "Migrate Treasury and UD Ops", migrationBatch(2)...)
	require.NoError(t, runProposal(treasury, 2))
	for _, contract := range []sdk.AccAddress{treasury, ops} {
		info := deps.App.WasmKeeper.GetContractInfo(deps.Ctx(), contract)
		require.NotNil(t, info)
		require.Equal(t, newCodeID, info.CodeID)
		require.Equal(t, contract.String(), info.Admin)
	}
	requireStatus(treasury, 2, "executed")
	requireStatus(ops, 2, "executed")
	finalSudoers, err := deps.App.SudoKeeper.Sudoers.Get(deps.Ctx())
	require.NoError(t, err)
	require.Equal(t, initialSudoers, finalSudoers)
	require.Equal(t, oldTreasuryConfig, query(treasury, `{"config":{}}`))
	require.Equal(t, oldOpsConfig, query(ops, `{"config":{}}`))
	require.JSONEq(t, "3", string(query(treasury, `{"reject_threshold":{}}`)))
	require.JSONEq(t, "2", string(query(ops, `{"reject_threshold":{}}`)))

	require.NoError(t, vote(ops, voter3, 1, "no"))
	requireStatus(ops, 1, "passed")
	require.NoError(t, vote(ops, owner, 1, "no"))
	requireStatus(ops, 1, "rejected")
	requireEventWithAttrs(t, deps.Ctx().EventManager().Events(), "wasm", map[string]string{
		"action": "vote", "previous_vote": "yes", "rejected_by": "no_threshold",
		"yes_weight": "1", "no_weight": "2",
	})
	require.ErrorContains(t, runProposal(ops, 1), "Proposal must have passed")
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
