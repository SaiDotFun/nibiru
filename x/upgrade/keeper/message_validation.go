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
// and execution see the same committed upgrade.
func (k Keeper) MessageValidationActive(ctx sdk.Context) bool {
	return k.messageValidationActive(ctx, false)
}

// MessageValidationActiveForAdmission checks the candidate height for CheckTx
// and recheck. Proposal, simulation, and delivery ante use the snapshot height.
func (k Keeper) MessageValidationActiveForAdmission(ctx sdk.Context, simulate bool) bool {
	return k.messageValidationActive(ctx, ctx.IsCheckTx() && !simulate)
}

func (k Keeper) messageValidationActive(ctx sdk.Context, checkNextBlock bool) bool {
	// Reading the activation metadata must not change historical gas use or
	// invoke the Wasm upgrade contract from inside a contract call.
	store := ctx.MultiStore().GetKVStore(k.storeKey)
	height := store.Get(messageValidationUpgradeHeightKey)
	if height == nil {
		return false
	}
	upgradeHeight := int64(sdk.BigEndianToUint64(height))
	// The check snapshot's header can have height zero after startup.
	// Historical query contexts have a block height and no committed metadata.
	snapshotHeight := max(ctx.BlockHeight(), ctx.LastCommittedHeight())
	return snapshotHeight > upgradeHeight || (checkNextBlock && snapshotHeight == upgradeHeight)
}
