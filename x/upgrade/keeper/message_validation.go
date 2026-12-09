package keeper

import sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

var messageValidationUpgradeHeightKey = []byte("messageValidationUpgradeHeight")

// EnableMessageValidation records the upgrade block in consensus state.
// Call this from an upgrade handler after its migrations succeed.
func (k Keeper) EnableMessageValidation(ctx sdk.Context) {
	store := ctx.KVStore(k.storeKey)
	if !store.Has(messageValidationUpgradeHeightKey) {
		store.Set(messageValidationUpgradeHeightKey, sdk.Uint64ToBigEndian(uint64(ctx.BlockHeight())))
	}
}

// MessageValidationActive uses the caller's state snapshot, including for
// historical queries. Validation starts on the next block, when both proposal
// and execution see the same committed upgrade. CheckTx looks one block ahead.
func (k Keeper) MessageValidationActive(ctx sdk.Context) bool {
	// Reading the activation metadata must not change historical gas use or
	// invoke the Wasm upgrade contract from inside a contract call.
	store := ctx.MultiStore().GetKVStore(k.storeKey)
	height := store.Get(messageValidationUpgradeHeightKey)
	if height == nil {
		return false
	}
	upgradeHeight := int64(sdk.BigEndianToUint64(height))
	return ctx.BlockHeight() > upgradeHeight ||
		(ctx.IsCheckTx() && ctx.BlockHeight() == upgradeHeight)
}
