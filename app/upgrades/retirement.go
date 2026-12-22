package upgrades

// RetiredStoreNames returns a fresh list so callers cannot mutate the
// retirement policy by modifying a plan. Do not reuse these IAVL prefixes
// even after the stores leave CommitInfo. Old database files may persist.
func RetiredStoreNames() []string {
	return []string{"authz", "devgas", "feeibc"}
}

// NewStoreRetirementUpgrade declares only the already disabled modules.
// This is deliberately absent from AllUpgrades until a cutover is selected.
// Anything needed from these stores must be migrated in a prior block.
// The startup loader checks the plan before BeginBlock runs migrations.
func NewStoreRetirementUpgrade(name string) Upgrade {
	u := NewVanillaUpgrade(name)
	u.StoreUpgrades.Deleted = RetiredStoreNames()
	return u
}
