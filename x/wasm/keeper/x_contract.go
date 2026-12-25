package keeper

import (
	"encoding/json"
	"fmt"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// XContract resolves the instance authorized for a protocol role at this height.
// The host checks the emitting address, never the code ID or contract creator.
func (k Keeper) XContract(ctx sdk.Context, role string) (sdk.AccAddress, bool) {
	// Both registry lookups must preserve gas use on the native path.
	addr := ctx.MultiStore().GetKVStore(k.storeKey).Get(append(types.XContractPrefix, role...))
	return addr, addr != nil
}

func (k Keeper) xRole(ctx sdk.Context, addr sdk.AccAddress) string {
	return string(ctx.MultiStore().GetKVStore(k.storeKey).Get(append(types.XRolePrefix, addr...)))
}

// RegisterXContract binds one role to one instance during genesis or a software
// upgrade. A code upgrade at the same address preserves the binding.
func (k Keeper) RegisterXContract(ctx sdk.Context, role string, addr sdk.AccAddress) error {
	info := k.GetContractInfo(ctx, addr)
	if info == nil {
		return types.ErrNoSuchContractFn(addr.String())
	}
	if err := types.ValidateXContract(role, addr, *info); err != nil {
		return err
	}
	if _, exists := k.XContract(ctx, role); exists || k.xRole(ctx, addr) != "" {
		return types.ErrDuplicate.Wrapf("X contract role %q or address %s already registered", role, addr)
	}
	store := ctx.KVStore(k.storeKey)
	store.Set(append(types.XContractPrefix, role...), addr)
	store.Set(append(types.XRolePrefix, addr...), []byte(role))
	return nil
}

// ImportXContractState writes one record into a contract's store while a
// module activates its protocol contract. It refuses a key the contract
// already holds.
func (k Keeper) ImportXContractState(ctx sdk.Context, addr sdk.AccAddress, key, value []byte) error {
	return k.importContractState(ctx, addr, []types.Model{{Key: key, Value: value}})
}

type callbackKey struct{}

// XMessage applies a native operation granted to one lifecycle callback.
type XMessage func(sdk.Context, json.RawMessage) error

type callback struct {
	actor  sdk.AccAddress
	apply  XMessage
	events *sdk.EventManager
}

// DispatchXMessage checks the immediate emitter even when nested Wasm calls
// inherit the callback context. Only the registered instance has this grant.
func DispatchXMessage(ctx sdk.Context, actor sdk.AccAddress, raw json.RawMessage) error {
	call, ok := ctx.Value(callbackKey{}).(callback)
	if !ok {
		return types.ErrUnknownMsg
	}
	if !call.actor.Equals(actor) {
		return fmt.Errorf("unauthorized X contract operation")
	}
	// Native events retain their SDK ordering, including message events filtered by Wasm.
	return call.apply(ctx.WithEventManager(call.events), raw)
}

// ExecuteXCallback commits the contract, its native writes and their events together.
// The block meter is infinite, so each callback has its own budget.
func (k *Keeper) ExecuteXCallback(ctx sdk.Context, role string, sender sdk.AccAddress, msg []byte, limit uint64, apply XMessage) (gas uint64, err error) {
	meter := sdk.NewGasMeter(limit)
	defer func() {
		gas = meter.GasConsumedToLimit()
		if recovered := recover(); recovered != nil {
			if _, ok := recovered.(sdk.ErrorOutOfGas); !ok {
				panic(recovered)
			}
			err = fmt.Errorf("%s callback exceeded gas limit %d", role, limit)
		}
	}()
	cache, commit := ctx.WithGasMeter(meter).CacheContext()
	addr, active := k.XContract(cache, role)
	if !active {
		return 0, fmt.Errorf("no registered instance for %s", role)
	}
	cache = cache.WithValue(callbackKey{}, callback{addr, apply, cache.EventManager()})
	_, err = NewDefaultPermissionKeeper(k).Execute(cache.WithEventManager(sdk.NewEventManager()), addr, sender, msg, nil)
	if err == nil {
		commit()
	}
	return gas, err
}

// AccountKeeper returns the account keeper the Wasm keeper uses.
func (k Keeper) AccountKeeper() types.AccountKeeper { return k.accountKeeper }
