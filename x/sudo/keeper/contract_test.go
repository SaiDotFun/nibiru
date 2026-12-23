package keeper_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/ante"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	"github.com/NibiruChain/nibiru/v2/x/sudo/keeper"
	tftypes "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

const evmZeroGas = "0x000000000000000000000000000000000000dEaD"

// seedNative writes policy to the native store, as a live chain has it
// before activation. Members are given unsorted and in mixed forms so the
// snapshot check covers normalization.
func seedNative(t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context) (root, member sdk.AccAddress) {
	root, member = testutil.NewAccAddress(), testutil.NewAccAddress()
	other := testutil.NewAccAddress()
	nibiru.SudoKeeper.Sudoers.Set(ctx, sudo.Sudoers{
		Root: root.String(),
		Roles: []sudo.RoleMembers{
			{Role: sudo.RoleTFOper, Members: []string{other.String(), member.String()}},
			{Role: sudo.RoleChainParams, Members: []string{member.String()}},
		},
	})
	nibiru.SudoKeeper.ZeroGasActors.Set(ctx, sudo.ZeroGasActors{
		Senders:                []string{member.String()},
		Contracts:              []string{other.String()},
		AlwaysZeroGasContracts: []string{evmZeroGas},
	})
	nibiru.SudoKeeper.WasmBlockHooksContract.Set(ctx, "")
	return root, member
}

func activate(t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context) sdk.AccAddress {
	t.Helper()
	require.NoError(t, nibiru.SudoKeeper.ActivateContract(ctx))
	addr, active := nibiru.SudoKeeper.ContractAddr(ctx)
	require.True(t, active)
	return addr
}

func TestActivateContractMovesState(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	k := nibiru.SudoKeeper
	_, active := k.ContractAddr(ctx)
	require.False(t, active, "unregistered chains keep the native store")
	root, _ := seedNative(t, nibiru, ctx)
	before := k.ExportGenesis(ctx)
	require.NoError(t, before.Sudoers.NormalizeRoles())

	addr := activate(t, nibiru, ctx)

	// The native copy is gone, so any reader that missed the binding fails.
	_, err := k.Sudoers.Get(ctx)
	require.Error(t, err)
	require.Equal(t, before, k.ExportGenesis(ctx))
	got, err := k.GetRootAddr(ctx)
	require.NoError(t, err)
	require.Equal(t, root, got)
	resp, err := k.QuerySudoers(ctx, &sudo.QuerySudoersRequest{})
	require.NoError(t, err)
	require.Equal(t, before.Sudoers, resp.Sudoers)

	info := nibiru.WasmKeeper.GetContractInfo(ctx, addr)
	require.Empty(t, info.Admin, "only a software upgrade can migrate x-sudo")
	require.True(t, nibiru.WasmKeeper.IsPinnedCode(ctx, info.CodeID))
	require.NoError(t, k.ActivateContract(ctx), "a second activation only validates")
	require.NoError(t, k.InitContract(ctx))
}

func TestActivateContractFailsWithoutNativeState(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	nibiru.SudoKeeper.Sudoers.Set(ctx, sudo.Sudoers{Root: "not-an-address"})
	require.Error(t, nibiru.SudoKeeper.ActivateContract(ctx))
	_, active := nibiru.SudoKeeper.ContractAddr(ctx)
	require.False(t, active, "a failed activation writes nothing")
}

func TestContractAdapterWrites(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	k := nibiru.SudoKeeper
	root, member := seedNative(t, nibiru, ctx)
	addr := activate(t, nibiru, ctx)
	stranger := testutil.NewAccAddress()

	// Role edits: root only, and they emit the native event.
	_, err := k.UpdateRoleMembers(ctx, &sudo.MsgUpdateRoleMembers{Sender: member.String(), Role: sudo.RoleWasmDeployer, Add: []string{stranger.String()}})
	require.Error(t, err)
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	_, err = k.UpdateRoleMembers(ctx, &sudo.MsgUpdateRoleMembers{Sender: root.String(), Role: sudo.RoleWasmDeployer, Add: []string{stranger.String()}})
	require.NoError(t, err)
	require.NoError(t, k.CheckPermissions(stranger, ctx, sudo.RoleWasmDeployer))
	events := ctx.EventManager().Events()
	require.Len(t, events, 1, "contract events stay hidden behind the native event")
	require.Equal(t, "nibiru.sudo.v1.EventUpdateSudoers", events[0].Type)
	_, err = k.UpdateRoleMembers(ctx, &sudo.MsgUpdateRoleMembers{Sender: root.String(), Role: sudo.RoleWasmDeployer, Remove: []string{stranger.String()}})
	require.NoError(t, err)
	require.Error(t, k.CheckPermissions(stranger, ctx, sudo.RoleWasmDeployer))

	// Zero-gas actors: chain_params members may edit.
	_, err = k.EditZeroGasActors(ctx, &sudo.MsgEditZeroGasActors{Sender: stranger.String(), Actors: sudo.ZeroGasActors{}})
	require.Error(t, err)
	actors := sudo.ZeroGasActors{Senders: []string{stranger.String(), stranger.String()}}
	_, err = k.EditZeroGasActors(ctx, &sudo.MsgEditZeroGasActors{Sender: member.String(), Actors: actors})
	require.NoError(t, err)
	require.Equal(t, []string{stranger.String()}, k.GetZeroGasActors(ctx).Senders)

	// Block hook registry: root only.
	hooks := sdk.AccAddress(make([]byte, wasmtypes.ContractAddrLen)).String()
	editHooks := func(sender sdk.AccAddress) error {
		_, err := k.EditSudoers(ctx, &sudo.MsgEditSudoers{
			Action: string(sudo.EditWasmBlockHooksContract), Contracts: []string{hooks}, Sender: sender.String(),
		})
		return err
	}
	require.Error(t, editHooks(member))
	require.NoError(t, editHooks(root))
	got, ok := k.GetWasmBlockHooksContract(ctx)
	require.True(t, ok)
	require.Equal(t, hooks, got.String())

	// Root rotation.
	_, err = k.ChangeRoot(ctx, &sudo.MsgChangeRoot{Sender: member.String(), NewRoot: member.String()})
	require.Error(t, err)
	_, err = k.ChangeRoot(ctx, &sudo.MsgChangeRoot{Sender: root.String(), NewRoot: member.String()})
	require.NoError(t, err)
	newRoot, err := k.GetRootAddr(ctx)
	require.NoError(t, err)
	require.Equal(t, member, newRoot)

	// Only the adapter account may submit the envelope. A user cannot reach
	// the contract with a forged signer, through a tx or the Wasm precompile.
	forged, err := json.Marshal(map[string]any{
		"sender": member.String(),
		"action": map[string]any{"change_root": map[string]string{"new_root": stranger.String()}},
	})
	require.NoError(t, err)
	_, err = wasmkeeper.NewDefaultPermissionKeeper(&nibiru.WasmKeeper).Execute(ctx, addr, stranger, forged, nil)
	require.ErrorContains(t, err, "unauthorized")
	_, err = wasmkeeper.NewDefaultPermissionKeeper(&nibiru.WasmKeeper).Execute(ctx, addr, member, forged, nil)
	require.ErrorContains(t, err, "unauthorized")
}

// TestContractConsumers checks every keeper copy made before the Wasm keeper
// existed. Activation deletes the native store, so a copy that missed the
// late binding would deny even the root.
func TestContractConsumers(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	ctx = ctx.WithChainID(appconst.SDK_CHAIN_ID_MAINNET)
	root, _ := seedNative(t, nibiru, ctx)
	// A copy taken before activation, as the ante handler holds one.
	zeroGasAnte := ante.AnteDecZeroGasActors{PublicKeepers: nibiru.PublicKeepers}
	activate(t, nibiru, ctx)
	k := nibiru.SudoKeeper

	actor, stranger := testutil.NewAccAddress(), testutil.NewAccAddress()
	for _, role := range []string{sudo.RoleTFOper, sudo.RoleChainParams, sudo.RoleWasmDeployer} {
		_, err := k.UpdateRoleMembers(ctx, &sudo.MsgUpdateRoleMembers{Sender: root.String(), Role: role, Add: []string{actor.String()}})
		require.NoError(t, err)
	}
	contract := testutil.NewAccAddress()
	evmContract := gethcommon.HexToAddress("0x00000000000000000000000000000000000000Aa")
	_, err := k.EditZeroGasActors(ctx, &sudo.MsgEditZeroGasActors{Sender: root.String(), Actors: sudo.ZeroGasActors{
		Senders: []string{actor.String()}, Contracts: []string{contract.String()},
		AlwaysZeroGasContracts: []string{evmContract.Hex()},
	}})
	require.NoError(t, err)

	t.Run("deployer guard", func(t *testing.T) {
		code := sudo.ContractWasm()
		_, _, err := wasmkeeper.NewDefaultPermissionKeeper(&nibiru.WasmKeeper).Create(ctx, stranger, code, nil)
		require.ErrorContains(t, err, "unauthorized")
		_, _, err = wasmkeeper.NewDefaultPermissionKeeper(&nibiru.WasmKeeper).Create(ctx, actor, code, nil)
		require.NoError(t, err)
	})

	t.Run("fees and proposal lanes", func(t *testing.T) {
		msg := &wasmtypes.MsgExecuteContract{Sender: actor.String(), Contract: contract.String(), Msg: []byte(`{}`)}
		tx := zeroGasTx{msgs: []sdk.Msg{msg}}
		require.True(t, ante.IsZeroGasActorTx(tx, nibiru.SudoKeeper.GetZeroGasActors(ctx)), "proposal lanes")
		var used uint64
		_, err := zeroGasAnte.AnteHandle(ctx.WithGasMeter(sdk.NewGasMeter(1_000_000)), tx, false,
			func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
				ctx.GasMeter().ConsumeGas(1_000, "execute")
				used = ctx.GasMeter().GasConsumed()
				return ctx, nil
			})
		require.NoError(t, err)
		require.Zero(t, used, "ante copy sees the contract's zero-gas actors")
	})

	t.Run("EVM", func(t *testing.T) {
		_, ok := nibiru.EvmKeeper.SudoKeeper.GetZeroGasEvmContracts(ctx)[evmContract]
		require.True(t, ok)
		params := nibiru.EvmKeeper.GetParams(ctx)
		_, err := nibiru.EvmKeeper.UpdateParams(ctx, &evm.MsgUpdateParams{Authority: stranger.String(), Params: params})
		require.Error(t, err)
		_, err = nibiru.EvmKeeper.UpdateParams(ctx, &evm.MsgUpdateParams{Authority: actor.String(), Params: params})
		require.NoError(t, err)
	})

	t.Run("mint", func(t *testing.T) {
		require.Error(t, nibiru.InflationKeeper.Sudo().ToggleInflation(ctx, false, stranger))
		require.NoError(t, nibiru.InflationKeeper.Sudo().ToggleInflation(ctx, false, actor))
	})

	t.Run("tokenfactory", func(t *testing.T) {
		_, err := nibiru.TokenFactoryKeeper.CreateDenom(ctx, &tftypes.MsgCreateDenom{Sender: stranger.String(), Subdenom: "late"})
		require.Error(t, err)
		_, err = nibiru.TokenFactoryKeeper.CreateDenom(ctx, &tftypes.MsgCreateDenom{Sender: actor.String(), Subdenom: "late"})
		require.NoError(t, err)
	})

	t.Run("consensus", func(t *testing.T) {
		addr, ok := nibiru.ConsensusKeeper.ContractAddr(ctx)
		require.True(t, ok)
		_, err := k.UpdateRoleMembers(ctx, &sudo.MsgUpdateRoleMembers{Sender: root.String(), Role: sudo.RoleWasmDeployer, Remove: []string{addr.String()}})
		require.NoError(t, err)
		require.Error(t, k.CheckPermissions(addr, ctx, sudo.RoleWasmDeployer))
		require.NoError(t, nibiru.ConsensusKeeper.EnsureXConsensus(ctx))
		require.NoError(t, k.CheckPermissions(addr, ctx, sudo.RoleWasmDeployer), "regranted through the adapter")
	})

	t.Run("block hooks", func(t *testing.T) {
		hookCtx := ctx.WithEventManager(sdk.NewEventManager())
		nibiru.WasmKeeper.BeginBlockWasmHooks(hookCtx)
		require.Empty(t, hookCtx.EventManager().Events(), "no registry configured")
		registry := sdk.AccAddress(make([]byte, wasmtypes.ContractAddrLen))
		_, err := k.EditSudoers(ctx, &sudo.MsgEditSudoers{
			Action: string(sudo.EditWasmBlockHooksContract), Contracts: []string{registry.String()}, Sender: root.String(),
		})
		require.NoError(t, err)
		nibiru.WasmKeeper.BeginBlockWasmHooks(hookCtx)
		events := hookCtx.EventManager().Events()
		require.Len(t, events, 1)
		require.Equal(t, wasmtypes.WasmBlockHookPlanFailedEventType("begin_block"), events[0].Type,
			"x/wasm queried the registry the contract names")
	})
}

// TestContractUpgradeConsumer activates x-sudo before x-upgrade, so the
// upgrade keeper's copy grants its deployer role through the adapter.
func TestContractUpgradeConsumer(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	require.False(t, nibiru.UpgradeKeeper.ContractActive(ctx))
	seedNative(t, nibiru, ctx)
	activate(t, nibiru, ctx)
	require.NoError(t, nibiru.UpgradeKeeper.ActivateContract(ctx))
	addr, ok := nibiru.UpgradeKeeper.ContractAddr(ctx)
	require.True(t, ok)
	require.NoError(t, nibiru.SudoKeeper.CheckPermissions(addr, ctx, sudo.RoleWasmDeployer))
}

func TestBindWasmReachesEarlierCopies(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	seedNative(t, nibiru, ctx)
	activate(t, nibiru, ctx)
	// A fresh keeper over the same store, copied before its binding.
	fresh := keeper.NewKeeper(nibiru.AppCodec(), nibiru.GetKey(sudo.StoreKey))
	early := fresh
	_, err := early.GetRootAddr(ctx)
	require.Error(t, err, "unbound copies read the emptied native store")
	fresh.BindWasm(&nibiru.WasmKeeper)
	_, err = early.GetRootAddr(ctx)
	require.NoError(t, err)
}

type zeroGasTx struct {
	sdk.Tx
	msgs []sdk.Msg
}

func (tx zeroGasTx) GetMsgs() []sdk.Msg { return tx.msgs }

// TestBoundKeeperIsUnchangedBeforeActivation checks that binding Wasm alone
// changes neither results nor gas (strategist D15). An unbound keeper is the
// base branch's behavior: its native paths are unchanged.
func TestBoundKeeperIsUnchangedBeforeActivation(t *testing.T) {
	nibiru, base := testapp.NewNibiruTestAppAndContext()
	root, member := seedNative(t, nibiru, base)
	unbound := keeper.NewKeeper(nibiru.AppCodec(), nibiru.GetKey(sudo.StoreKey))
	hooks := sdk.AccAddress(make([]byte, wasmtypes.ContractAddrLen)).String()
	run := func(k keeper.Keeper) (uint64, []error) {
		ctx, _ := base.CacheContext()
		ctx = ctx.WithGasMeter(sdk.NewGasMeter(10_000_000))
		_, rootErr := k.GetRootAddr(ctx)
		k.GetZeroGasActors(ctx)
		k.GetWasmBlockHooksContract(ctx)
		errs := []error{
			rootErr,
			k.CheckPermissions(member, ctx, sudo.RoleChainParams),
			k.CheckPermissions(member, ctx, sudo.RoleWasmDeployer),
		}
		_, err := k.UpdateRoleMembers(ctx, &sudo.MsgUpdateRoleMembers{Sender: root.String(), Role: sudo.RoleWasmDeployer, Add: []string{member.String()}})
		errs = append(errs, err)
		_, err = k.EditZeroGasActors(ctx, &sudo.MsgEditZeroGasActors{Sender: member.String(), Actors: sudo.ZeroGasActors{Senders: []string{root.String()}}})
		errs = append(errs, err)
		_, err = k.EditSudoers(ctx, &sudo.MsgEditSudoers{Action: string(sudo.EditWasmBlockHooksContract), Contracts: []string{hooks}, Sender: root.String()})
		errs = append(errs, err)
		_, err = k.ChangeRoot(ctx, &sudo.MsgChangeRoot{Sender: member.String(), NewRoot: member.String()})
		errs = append(errs, err)
		_, err = k.ChangeRoot(ctx, &sudo.MsgChangeRoot{Sender: root.String(), NewRoot: member.String()})
		errs = append(errs, err)
		return ctx.GasMeter().GasConsumed(), errs
	}
	wantGas, wantErrs := run(unbound)
	gotGas, gotErrs := run(nibiru.SudoKeeper)
	require.Equal(t, wantGas, gotGas)
	require.Equal(t, fmt.Sprint(wantErrs), fmt.Sprint(gotErrs))
}

// TestInitContractAfterImport replays what an imported genesis does: sudo
// genesis writes the exported view to the native store, then InitContract
// finds the registered instance and removes that copy.
func TestInitContractAfterImport(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	k := nibiru.SudoKeeper
	seedNative(t, nibiru, ctx)
	activate(t, nibiru, ctx)
	exported := k.ExportGenesis(ctx)

	k.InitGenesis(ctx, *exported)
	_, err := k.Sudoers.Get(ctx)
	require.NoError(t, err, "sudo genesis wrote the native copy")
	require.NoError(t, k.InitContract(ctx))
	_, err = k.Sudoers.Get(ctx)
	require.Error(t, err, "the contract owns the policy")
	require.Equal(t, exported, k.ExportGenesis(ctx))
}

func TestInitContractWithoutInstance(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	seedNative(t, nibiru, ctx)
	require.NoError(t, nibiru.SudoKeeper.InitContract(ctx))
	_, err := nibiru.SudoKeeper.Sudoers.Get(ctx)
	require.NoError(t, err, "unregistered chains keep the native store")
}

// TestActivationCheckCatchesDrift changes the native policy between the
// snapshot and the activation, so the contract no longer holds the snapshot.
func TestActivationCheckCatchesDrift(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	k := nibiru.SudoKeeper
	_, member := seedNative(t, nibiru, ctx)
	check, err := k.ActivationCheck(ctx)
	require.NoError(t, err)
	k.Sudoers.Set(ctx, sudo.Sudoers{Root: member.String()})
	require.NoError(t, xcontract.ActivateAll(ctx, k.Contract()))
	require.ErrorContains(t, check(ctx), "differs from native state")
}

// TestCorruptContractStateDoesNotHalt: BeginBlock reads the hook registry
// through x/sudo, so unreadable contract state must fall back, not panic.
func TestCorruptContractStateDoesNotHalt(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	k := nibiru.SudoKeeper
	seedNative(t, nibiru, ctx)
	addr := activate(t, nibiru, ctx)
	store := prefix.NewStore(ctx.KVStore(nibiru.GetKey(wasmtypes.StoreKey)), wasmtypes.GetContractStorePrefix(addr))
	for _, key := range []string{"zero_gas_actors", "wasm_block_hooks_contract"} {
		store.Set([]byte(key), []byte("{"))
	}
	require.Equal(t, sudo.DefaultZeroGasActors(), k.GetZeroGasActors(ctx))
	_, ok := k.GetWasmBlockHooksContract(ctx)
	require.False(t, ok)
	require.NotPanics(t, func() { nibiru.WasmKeeper.BeginBlockWasmHooks(ctx) })
}

// TestActivateContractOverEmptyAccount: anyone can send coins to the predicted
// x-sudo address before the upgrade. Activation must still succeed and keep them.
func TestActivateContractOverEmptyAccount(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	seedNative(t, nibiru, ctx)
	c := nibiru.SudoKeeper.Contract()
	hash := sha256.Sum256(c.Code)
	predicted := wasmkeeper.BuildContractAddressPredictable(hash[:], c.Creator, []byte(c.Label), nil)
	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 7_654_321))
	require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, predicted, coins))
	before := nibiru.AccountKeeper.GetAccount(ctx, predicted)

	require.Equal(t, predicted, activate(t, nibiru, ctx))
	require.Equal(t, coins, nibiru.BankKeeper.GetAllBalances(ctx, predicted))
	require.Equal(t, before, nibiru.AccountKeeper.GetAccount(ctx, predicted))
}
