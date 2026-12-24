package upgrades

import store "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"

// InertStoreRetirement removes the disabled and retired module stores in one upgrade.
// Any data needed later must be migrated before the cutover block.
type InertStoreRetirement struct {
	DefaultUpgradeHandler
}

// RetiredStoreNames returns a new slice so edits to a plan cannot change
// the expected layout. Old databases may still contain these prefixes.
func (InertStoreRetirement) RetiredStoreNames() []string {
	return []string{"authz", "devgas", "feeibc", "feegrant", "crisis", "oracle"}
}

// Upgrade is deliberately absent from AllUpgrades until a cutover is selected.
func (h InertStoreRetirement) Upgrade(name string) Upgrade {
	return Upgrade{
		UpgradeName:   name,
		Handler:       h,
		StoreUpgrades: store.StoreUpgrades{Deleted: h.RetiredStoreNames()},
	}
}
