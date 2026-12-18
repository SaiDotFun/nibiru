package keeper

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// XContract resolves the instance authorized for a protocol role at this height.
// The host checks the emitting address, never the code ID or contract creator.
func (k Keeper) XContract(ctx sdk.Context, role string) (sdk.AccAddress, bool) {
	addr := ctx.KVStore(k.storeKey).Get(append(types.XContractPrefix, role...))
	return addr, addr != nil
}

func (k Keeper) xRole(ctx sdk.Context, addr sdk.AccAddress) string {
	return string(ctx.KVStore(k.storeKey).Get(append(types.XRolePrefix, addr...)))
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
