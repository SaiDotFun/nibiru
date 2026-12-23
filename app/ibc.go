package app

import (
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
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

// retiredIBCStoreKeys are the stores the IBC retirement upgrade deletes.
var retiredIBCStoreKeys = upgrades.UpgradeIBCRetirement.StoreUpgrades.Deleted
