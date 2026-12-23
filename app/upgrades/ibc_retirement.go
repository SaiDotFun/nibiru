package upgrades

import (
	store "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// UpgradeIBCRetirement removes IBC, interchain accounts, 08-wasm and
// capability, plus params, crisis and the native oracle. The binary that
// drops them must only run from this plan's height. crisis and oracle are
// also in InertStoreRetirement (step 2a); a store an earlier upgrade already
// deleted is skipped. The name is a placeholder until governance schedules the upgrade.
var UpgradeIBCRetirement = Upgrade{
	UpgradeName: "ibc-retirement",
	Handler:     DefaultUpgradeHandler{},
	StoreUpgrades: store.StoreUpgrades{Deleted: []string{
		"transfer", "feeibc", "ibc", "icahost", "icacontroller", "08-wasm",
		"capability", "params", "crisis", "oracle",
	}},
}
