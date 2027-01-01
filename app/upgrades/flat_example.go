//go:build nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package upgrades

import "strings"

// The handler only runs module migrations. Startup selects the store first.
func init() {
	u := NewVanillaUpgrade("e2e-x-upgrade-next")
	u.FlatStore = &FlatActivation{
		ChainIDs: []string{"nibiru-localnet-0"},
		Stores:   strings.Fields("acc bank consensus crisis distribution epochs evidence evm gov inflation oracle params slashing staking sudo tokenfactory upgrade wasm"),
	}
	AllUpgrades = append(AllUpgrades, u)
}
