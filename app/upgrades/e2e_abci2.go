//go:build nibiru_upgrade_e2e_abci2

package upgrades

// Register the rehearsal name only in the localnet candidate binary.
// The retained-state rehearsal enables the new message validation.
func init() {
	AllUpgrades = append(AllUpgrades, NewMessageValidationUpgrade("e2e-abci-v2"))
}
