//go:build nibiru_upgrade_e2e_abci2

package upgrades

// Register the rehearsal name only in the localnet candidate binary.
func init() {
	upgrade := Upgrade2_25_0
	upgrade.UpgradeName = "e2e-abci-v2"
	AllUpgrades = append(AllUpgrades, upgrade)
}
