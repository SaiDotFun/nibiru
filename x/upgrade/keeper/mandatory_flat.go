//go:build nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package keeper

// MandatoryFlatPlan is only registered in the isolated scheduled successor.
const MandatoryFlatPlan = "e2e-x-upgrade-next"
