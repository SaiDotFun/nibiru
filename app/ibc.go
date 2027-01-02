package app

// Names of the retired IBC modules. Their module accounts stay in state and
// stay blocked from receiving funds; their stores are deleted by the upgrade
// that removes IBC.
const (
	retiredIBCTransferModule = "transfer"
	retiredICAModule         = "interchainaccounts"
	deprecatedIBCFeeStoreKey = "feeibc"
)
