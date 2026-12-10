//go:build nibiru_upgrade_e2e_abci2

package upgrades

// Register the rehearsal name only in the localnet candidate binary.
// The retained-state rehearsal uses the regular module migration handler.
func init() {
	AllUpgrades = append(AllUpgrades, NewVanillaUpgrade("e2e-abci-v2"))
}
