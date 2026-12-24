package upgrades

import store "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"

// Upgrade2_27_0 is provisional. Keep it out of AllUpgrades until activation.
var Upgrade2_27_0 = Upgrade{
	UpgradeName: "v2.27.0",
	Handler:     Handler_v2_27{},
	StoreUpgrades: store.StoreUpgrades{
		Deleted: Handler_v2_27{}.RetiredStoreNames(),
	},
}

// Handler_v2_27 runs standard migrations after the loader detaches the stores.
type Handler_v2_27 struct {
	DefaultUpgradeHandler
}

// RetiredStoreNames returns a fresh slice so plan edits cannot change the
// expected layout. Old databases may still contain these prefixes.
func (Handler_v2_27) RetiredStoreNames() []string {
	return []string{"authz", "devgas", "feeibc"}
}
