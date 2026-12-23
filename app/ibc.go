package app

import (
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
)

// Names of the retired IBC modules. Their module accounts stay in state and
// stay blocked from receiving funds; their stores are deleted by the upgrade
// that removes IBC.
const (
	retiredIBCTransferModule = "transfer"
	retiredICAModule         = "interchainaccounts"
	deprecatedIBCFeeStoreKey = "feeibc"
)

// registerRetiredIBCTypes keeps transactions, proposals and grants written
// while IBC ran decodable for queries.
func registerRetiredIBCTypes(registry codectypes.InterfaceRegistry) {
	ibclegacy.RegisterInterfaces(registry)
}

// retiredIBCStoreKeys are the stores the IBC removal upgrade deletes. The
// upgrade binary must mount them only when it loads at the upgrade height,
// with them listed in StoreUpgrades.Deleted: rootmulti deletes a store only
// while it is mounted, and a store mounted again on a later restart would come
// back empty and change the app hash.
var retiredIBCStoreKeys = []string{
	retiredIBCTransferModule, // transfer
	deprecatedIBCFeeStoreKey, // feeibc
	"ibc",
	"icahost",
	"icacontroller",
	"08-wasm",
	"capability",
}
