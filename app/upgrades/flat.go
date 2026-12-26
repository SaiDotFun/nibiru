package upgrades

import (
	"fmt"
	"slices"
)

// FlatActivation pins the chains and the full persistent layout at U-1.
// Keep this entry and its chain IDs in every later release. Switched nodes need it.
type FlatActivation struct {
	ChainIDs []string
	Stores   []string
}

// FlatUpgrade returns the single flat transition compiled for this chain.
func FlatUpgrade(chainID string) (*Upgrade, error) {
	var match *Upgrade
	for i := range AllUpgrades {
		u := &AllUpgrades[i]
		if u.FlatStore == nil || !slices.Contains(u.FlatStore.ChainIDs, chainID) {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("multiple flat upgrades for chain %q", chainID)
		}
		match = u
	}
	return match, nil
}

func (u Upgrade) ValidateFlatLayout(stores []string) error {
	if u.FlatStore == nil || u.UpgradeName == "" || u.Handler == nil || len(u.FlatStore.ChainIDs) == 0 || slices.Contains(u.FlatStore.ChainIDs, "") {
		return fmt.Errorf("incomplete flat activation %q", u.UpgradeName)
	}
	changes := u.StoreUpgrades
	var deleted []string
	if u.UpgradeName == "v3.0.0" {
		deleted = []string{"authz", "devgas", "feeibc", "feegrant"}
	}
	if len(changes.Added)+len(changes.Renamed) != 0 || !slices.Equal(changes.Deleted, deleted) {
		return fmt.Errorf("cannot change stores during flat upgrade")
	}
	want := slices.Clone(u.FlatStore.Stores)
	for _, name := range deleted {
		if !slices.Contains(want, name) {
			return fmt.Errorf("missing retirement store %q before the switch", name)
		}
	}
	got := slices.Clone(stores)
	slices.Sort(want)
	slices.Sort(got)
	if len(want) == 0 || slices.Contains(want, "") || len(slices.Compact(slices.Clone(want))) != len(want) || !slices.Equal(want, got) {
		return fmt.Errorf("flat upgrade %q expects stores %q, got %q", u.UpgradeName, want, got)
	}
	return nil
}
