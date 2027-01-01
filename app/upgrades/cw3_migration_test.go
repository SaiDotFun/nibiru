package upgrades_test

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

const (
	cw3V210Artifact = "cw3_flex_multisig_v2_1_0.wasm.gz"
	cw3V300Artifact = "cw3_flex_multisig_v3_0_0.wasm.gz"
)

func TestCW3FlexMultisigMigration(t *testing.T) {
	for _, test := range []struct{ sourceVersion, targetVersion, source, target string }{
		{"1.0.1", "2.1.0", artifactCW3FlexMultisig, cw3V210Artifact},
		{"1.0.1", "3.0.0", artifactCW3FlexMultisig, cw3V300Artifact},
		{"2.1.0", "3.0.0", cw3V210Artifact, cw3V300Artifact},
	} {
		t.Run(test.sourceVersion+"_to_"+test.targetVersion, func(t *testing.T) {
			testCW3FlexMultisigMigration(t, test.source, test.target, test.targetVersion)
		})
	}
}

func testCW3FlexMultisigMigration(t *testing.T, source, target, targetVersion string) {
	splitStorage := target == cw3V300Artifact
	t.Helper()
	deps := evmtest.SharedTestDeps()
	deps.SetCtx(deps.Ctx().WithChainID(appconst.SDK_CHAIN_ID_MAINNET))
	wasm := wasmkeeper.NewDefaultPermissionKeeper(deps.App.WasmKeeper)
	owner := deps.Sender.NibiruAddr
	deployer := evmtest.NewEthPrivAcc().NibiruAddr
	voter2 := evmtest.NewEthPrivAcc().NibiruAddr
	voter3 := evmtest.NewEthPrivAcc().NibiruAddr
	votingPeriod := uint64(3600)

	// Bootstrap the deployed contracts on the guarded chain, then transfer
	// sudo root to Treasury as on Cataclysm.
	deps.App.SudoKeeper.Sudoers.Set(deps.Ctx(), sudo.Sudoers{
		Root:  owner.String(),
		Roles: []sudo.RoleMembers{{Role: sudo.RoleWasmDeployer, Members: []string{deployer.String()}}},
	})
	groupCodeID := storeWasmArtifact(t, deps, artifactCW4Group)
	oldCodeID := storeWasmArtifact(t, deps, source)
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
	if splitStorage {
		executeCW4UpdateAdmin(t, deps, opsGroup, owner, ops)
		executeCW4UpdateAdmin(t, deps, treasuryGroup, owner, treasury)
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
	if source == artifactCW3FlexMultisig {
		require.ErrorContains(t, vote(ops, voter3, 1, "no"), "expired")
	}

	// An existing deployer uploads directly. The legacy CW3 cannot store the
	// full artifact in a proposal. Only the two CW3s can use the new code.
	bytecode, err := os.ReadFile(filepath.Join(artifactDir, target))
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

	wasmExecute := func(contract sdk.AccAddress, action string, payload map[string]any) map[string]any {
		return map[string]any{"wasm": map[string]any{"execute": map[string]any{
			"contract_addr": contract.String(), "funds": []any{},
			"msg": mustJSON(t, map[string]any{action: payload}),
		}}}
	}
	configure := func(cw3, cw4 sdk.AccAddress) []map[string]any {
		if !splitStorage {
			return nil
		}
		return []map[string]any{
			wasmExecute(cw4, "add_hook", map[string]any{"addr": cw3.String()}),
			wasmExecute(cw3, "update_config", map[string]any{"executor": "member"}),
		}
	}

	// Proposal 2 on UD Ops passes, but is blocked by the guard when executed alone.
	opsMessages := append([]map[string]any{migrate(ops, 2)}, configure(ops, opsGroup)...)
	propose(ops, "Migrate UD Ops", opsMessages...)
	require.NoError(t, vote(ops, voter2, 2, "yes"))
	require.ErrorIs(t, canDeploy(ops), sudo.ErrUnauthorized)
	require.ErrorContains(t, runProposal(ops, 2), "Wasm contract migration")
	require.Equal(t, oldCodeID, deps.App.WasmKeeper.GetContractInfo(deps.Ctx(), ops).CodeID)
	requireStatus(ops, 2, "passed")

	migrationBatch := func(opsProposalID uint64) []map[string]any {
		return append([]map[string]any{
			migrate(treasury, 3),
			stargate(&sudo.MsgUpdateRoleMembers{Sender: treasury.String(), Role: sudo.RoleWasmDeployer, Add: []string{ops.String()}}),
			wasmExecute(ops, "execute", map[string]any{"proposal_id": opsProposalID}),
			stargate(&sudo.MsgUpdateRoleMembers{Sender: treasury.String(), Role: sudo.RoleWasmDeployer, Remove: []string{ops.String()}}),
		}, configure(treasury, treasuryGroup)...)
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

	if splitStorage {
		propose(ops, "Old proposal that will expire")
		deps.SetCtx(deps.Ctx().WithBlockTime(deps.Ctx().BlockTime().Add(time.Duration(votingPeriod+1) * time.Second)))
		requireStatus(ops, 4, "rejected")
	}

	// The batch with a valid threshold migrates both contracts and revokes the grant.
	passTreasuryProposal(2, "Migrate Treasury and UD Ops", migrationBatch(2)...)
	require.NoError(t, runProposal(treasury, 2))
	for _, contract := range []sdk.AccAddress{treasury, ops} {
		info := deps.App.WasmKeeper.GetContractInfo(deps.Ctx(), contract)
		require.NotNil(t, info)
		require.Equal(t, newCodeID, info.CodeID)
		require.Equal(t, contract.String(), info.Admin)
		require.JSONEq(t, string(mustJSON(t, map[string]string{
			"contract": "crates.io:cw3-flex-multisig", "version": targetVersion,
		})), string(deps.App.WasmKeeper.QueryRaw(deps.Ctx(), contract, []byte("contract_info"))))
	}
	requireStatus(treasury, 2, "executed")
	requireStatus(ops, 2, "executed")
	finalSudoers, err := deps.App.SudoKeeper.Sudoers.Get(deps.Ctx())
	require.NoError(t, err)
	require.Equal(t, initialSudoers, finalSudoers)
	if splitStorage {
		for _, entry := range []struct {
			contract, group sdk.AccAddress
			count           int
			threshold       uint64
			oldConfig       []byte
		}{
			{treasury, treasuryGroup, 2, 3, oldTreasuryConfig},
			{ops, opsGroup, 4, 2, oldOpsConfig},
		} {
			var before, after map[string]any
			require.NoError(t, json.Unmarshal(entry.oldConfig, &before))
			require.NoError(t, json.Unmarshal(query(entry.contract, `{"config":{}}`), &after))
			before["executor"] = "member"
			before["reject_threshold"] = float64(entry.threshold)
			require.Equal(t, before, after)
			require.JSONEq(t, string(mustJSON(t, map[string]any{"hooks": []string{entry.contract.String()}})),
				string(query(entry.group, `{"hooks":{}}`)))
			require.Equal(t, "1", string(deps.App.WasmKeeper.QueryRaw(deps.Ctx(), entry.contract, []byte("migration_cursor"))))
			for range entry.count {
				require.NoError(t, execute(entry.contract, deployer, "migrate_proposals", map[string]any{"limit": 1}))
			}
			require.Equal(t, fmt.Sprint(entry.count+1), string(deps.App.WasmKeeper.QueryRaw(deps.Ctx(), entry.contract, []byte("migration_cursor"))))
			require.Empty(t, deps.App.WasmKeeper.QueryRaw(deps.Ctx(), entry.contract, binary.BigEndian.AppendUint64([]byte("\x00\x09proposals"), 2)))
		}
		requireStatus(ops, 4, "rejected")
		require.ErrorContains(t, execute(ops, deployer, "execute", map[string]any{"proposal_id": 1}), "Unauthorized")
	} else {
		require.Equal(t, oldTreasuryConfig, query(treasury, `{"config":{}}`))
		require.Equal(t, oldOpsConfig, query(ops, `{"config":{}}`))
	}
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
	if splitStorage {
		require.NoError(t, execute(ops, owner, "repropose", map[string]any{"proposal_id": 4}))
		requireStatus(ops, 5, "open")
		require.JSONEq(t, string(query(ops, `{"proposal_body":{"proposal_id":4}}`)),
			string(query(ops, `{"proposal_body":{"proposal_id":5}}`)))

		for range 50 {
			require.NoError(t, execute(treasury, owner, "propose", map[string]any{
				"title": "State-only query gas", "description": strings.Repeat("x", 700), "msgs": []any{},
			}))
		}
		for _, request := range []string{
			`{"list_proposals":{"start_after":2,"limit":100}}`,
			`{"reverse_proposals":{"limit":100}}`,
		} {
			response, gas, err := deps.App.WasmKeeper.QuerySmartBounded(deps.Ctx(), treasury, []byte(request), 3_000_000)
			require.NoError(t, err)
			var page struct {
				Proposals     []json.RawMessage `json:"proposals"`
				ProposalCount int               `json:"proposal_count"`
			}
			require.NoError(t, json.Unmarshal(response, &page))
			require.Len(t, page.Proposals, 50)
			require.Equal(t, 52, page.ProposalCount)
			t.Logf("50-proposal query: %d gas, %d response bytes", gas, len(response))
		}
	}
}

func TestCW3RejectionSurvivesAnOutOfGasRefundClaim(t *testing.T) {
	deps := evmtest.SharedTestDeps()
	wasm := wasmkeeper.NewDefaultPermissionKeeper(deps.App.WasmKeeper)
	owner := deps.Sender.NibiruAddr
	voter := evmtest.NewEthPrivAcc().NibiruAddr
	deposit := sdk.NewInt64Coin("unibi", 1000)
	group := instantiateCW4Group(t, deps, storeWasmArtifact(t, deps, artifactCW4Group), owner, owner,
		[]cw4Member{{Addr: owner.String(), Weight: 1}, {Addr: voter.String(), Weight: 1}}, "refund group")
	codeID := storeWasmArtifact(t, deps, cw3V210Artifact)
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
