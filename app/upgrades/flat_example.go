//go:build nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package upgrades

import "strings"

// The handler only runs module migrations. Startup selects the store first.
func init() {
	u := NewVanillaUpgrade("e2e-x-upgrade-next")
	u.FlatStore = &FlatActivation{
		ChainIDs: []string{"nibiru-localnet-0"},
		Stores:   strings.Fields("08-wasm acc bank capability consensus crisis distribution epochs evidence evm gov ibc icacontroller icahost inflation oracle params slashing staking sudo tokenfactory transfer upgrade wasm"),
	}
	AllUpgrades = append(AllUpgrades, u)
}
