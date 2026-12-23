package keeper

import (
	"bytes"
	"encoding/json"
	"fmt"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

// ContractRole is the x/wasm role that marks the x-sudo instance as the
// authority. Without it, the keeper reads and writes its own store.
const ContractRole = "x/sudo"

const contractLabel = "x-sudo"

// Raw keys of the x-sudo contract's Items. Policy reads use them directly:
// no VM call, no block time, and no reentry while the Wasm keeper is checking
// a deployer.
var (
	rawSudoers       = []byte("sudoers")
	rawZeroGasActors = []byte("zero_gas_actors")
	rawHooksContract = []byte("wasm_block_hooks_contract")
	rawAdapter       = []byte("adapter")
)

// ContractSender is the module account that creates x-sudo and forwards
// validated protobuf messages to it. The contract accepts writes only from it.
func ContractSender() sdk.AccAddress { return authtypes.NewModuleAddress("x-sudo-adapter") }

// contractBinding is shared by every copy of the Keeper. Consumers that copy
// the keeper before the Wasm keeper exists see the binding once it is set.
type contractBinding struct {
	wasm *wasmkeeper.Keeper
}

// BindWasm connects the keeper, and every earlier copy of it, to x/wasm.
func (k Keeper) BindWasm(wasm *wasmkeeper.Keeper) { k.contract.wasm = wasm }

// ContractAddr returns the registered x-sudo instance, if activated. The
// lookup is free, so binding Wasm does not change gas used before activation.
func (k Keeper) ContractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	if k.contract.wasm == nil {
		return nil, false
	}
	return k.contract.wasm.XContract(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), ContractRole)
}

func (k Keeper) readRaw(ctx sdk.Context, addr sdk.AccAddress, key []byte, out any) error {
	data := k.contract.wasm.QueryRaw(ctx, addr, key)
	if data == nil {
		return fmt.Errorf("x-sudo state %q not found", key)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode x-sudo state %q: %w", key, err)
	}
	return nil
}

func (k Keeper) getSudoers(ctx sdk.Context) (state sudo.Sudoers, err error) {
	if addr, active := k.ContractAddr(ctx); active {
		err = k.readRaw(ctx, addr, rawSudoers, &state)
		return state, err
	}
	return k.Sudoers.Get(ctx)
}

func (k Keeper) getZeroGasActors(ctx sdk.Context) sudo.ZeroGasActors {
	addr, active := k.ContractAddr(ctx)
	if !active {
		return k.ZeroGasActors.GetOr(ctx, sudo.DefaultZeroGasActors())
	}
	var actors sudo.ZeroGasActors
	if err := k.readRaw(ctx, addr, rawZeroGasActors, &actors); err != nil {
		// BeginBlock and the ante handler read this; never halt on bad state.
		ctx.Logger().Error("x/sudo: read zero-gas actors", "err", err)
		return sudo.DefaultZeroGasActors()
	}
	return actors
}

func (k Keeper) getWasmBlockHooksContract(ctx sdk.Context) string {
	addr, active := k.ContractAddr(ctx)
	if !active {
		return k.WasmBlockHooksContract.GetOr(ctx, "")
	}
	var contract string
	if err := k.readRaw(ctx, addr, rawHooksContract, &contract); err != nil {
		// x/wasm reads this in BeginBlock: no registry is safer than a halt.
		ctx.Logger().Error("x/sudo: read wasm block hooks contract", "err", err)
		return ""
	}
	return contract
}

// forward runs one action as the adapter account. The handler has already
// validated the protobuf message; sender is its signer. Contract events are
// dropped so the module keeps emitting exactly its native events.
func (k Keeper) forward(ctx sdk.Context, addr sdk.AccAddress, sender string, action any) error {
	msg, err := json.Marshal(map[string]any{"sender": sender, "action": action})
	if err != nil {
		return err
	}
	_, err = wasmkeeper.NewDefaultPermissionKeeper(k.contract.wasm).Execute(
		ctx.WithEventManager(sdk.NewEventManager()), addr, ContractSender(), msg, nil,
	)
	if err != nil {
		return fmt.Errorf("x-sudo: %w", err)
	}
	return nil
}

// Contract describes x-sudo for [xcontract.ActivateAll]. The contract takes
// its state as top-level instantiate fields and stores each in its own Item,
// which the raw reads above use. Pair it with [Keeper.ActivationCheck].
func (k Keeper) Contract() xcontract.Contract[xcontract.None] {
	var legacyKeys [][]byte
	for _, namespace := range []collections.Namespace{
		sudo.NamespaceSudoers, sudo.NamespaceZeroGasActors, sudo.NamespaceWasmBlockHooksContract,
	} {
		legacyKeys = append(legacyKeys, append(namespace.Prefix(), sdk.Uint64ToBigEndian(0)...))
	}
	return xcontract.Contract[xcontract.None]{
		Wasm:       k.contract.wasm,
		Role:       ContractRole,
		Label:      contractLabel,
		Creator:    ContractSender(),
		Code:       sudo.ContractWasm(),
		Fields:     []xcontract.Field{{Key: string(rawAdapter), Value: ContractSender().String()}},
		Store:      k.storeKey,
		LegacyKeys: legacyKeys,
		Instantiate: func(ctx sdk.Context) (map[string]any, error) {
			snapshot, err := k.legacySnapshot(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"sudoers":                   snapshot.Sudoers,
				"zero_gas_actors":           snapshot.ZeroGasActors,
				"wasm_block_hooks_contract": snapshot.WasmBlockHooksContract,
			}, nil
		},
	}
}

// ActivationCheck snapshots the native policy before activation. The returned
// check, run after [xcontract.ActivateAll] in the same context, fails unless
// the contract holds exactly that policy. x-sudo has no "state" Item for the
// helper to compare.
func (k Keeper) ActivationCheck(ctx sdk.Context) (func(sdk.Context) error, error) {
	snapshot, err := k.legacySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return func(ctx sdk.Context) error {
		addr, active := k.ContractAddr(ctx)
		if !active {
			return fmt.Errorf("x-sudo is not active")
		}
		return k.matchSnapshot(ctx, addr, snapshot)
	}, nil
}

// ActivateContract moves the sudo policy into the embedded x-sudo contract.
// Call it from an upgrade handler after module migrations. Code upload and
// instantiation run before the role is registered, while the deployer guard
// still reads the native store. The instance has no admin: only a later
// software upgrade can migrate its code, so the sudo root cannot rewrite the
// rules that define its own powers.
func (k Keeper) ActivateContract(ctx sdk.Context) error {
	if k.contract.wasm == nil {
		return fmt.Errorf("x/sudo Wasm keeper not bound")
	}
	if _, active := k.ContractAddr(ctx); active {
		return k.Contract().Activate(ctx)
	}
	cache, commit := ctx.CacheContext()
	check, err := k.ActivationCheck(cache)
	if err != nil {
		return err
	}
	if err := xcontract.ActivateAll(cache, k.Contract()); err != nil {
		return err
	}
	if err := check(cache); err != nil {
		return err
	}
	commit()
	return nil
}

// InitContract runs after module genesis. When Wasm genesis imported a
// registered x-sudo instance, the contract owns the policy and the copy that
// sudo genesis wrote to the native store is removed.
func (k Keeper) InitContract(ctx sdk.Context) error {
	if k.contract.wasm == nil {
		return nil
	}
	return k.Contract().Init(ctx, false)
}

// legacySnapshot is the native state in the contract's canonical form.
func (k Keeper) legacySnapshot(ctx sdk.Context) (sudo.GenesisState, error) {
	state, err := k.Sudoers.Get(ctx)
	if err != nil {
		return sudo.GenesisState{}, fmt.Errorf("read native sudo state: %w", err)
	}
	if err := state.NormalizeRoles(); err != nil {
		return sudo.GenesisState{}, err
	}
	if state.Roles == nil {
		state.Roles = []sudo.RoleMembers{}
	}
	actors := k.ZeroGasActors.GetOr(ctx, sudo.DefaultZeroGasActors())
	return sudo.GenesisState{
		Sudoers:                state,
		ZeroGasActors:          &actors,
		WasmBlockHooksContract: k.WasmBlockHooksContract.GetOr(ctx, ""),
	}, nil
}

func (k Keeper) matchSnapshot(ctx sdk.Context, addr sdk.AccAddress, want sudo.GenesisState) error {
	var got sudo.GenesisState
	got.ZeroGasActors = new(sudo.ZeroGasActors)
	if err := k.readRaw(ctx, addr, rawSudoers, &got.Sudoers); err != nil {
		return err
	}
	if err := k.readRaw(ctx, addr, rawZeroGasActors, got.ZeroGasActors); err != nil {
		return err
	}
	if err := k.readRaw(ctx, addr, rawHooksContract, &got.WasmBlockHooksContract); err != nil {
		return err
	}
	wantBz, err := want.Marshal()
	if err != nil {
		return err
	}
	gotBz, err := got.Marshal()
	if err != nil {
		return err
	}
	if !bytes.Equal(wantBz, gotBz) {
		return fmt.Errorf("x-sudo contract state differs from native state")
	}
	return nil
}
