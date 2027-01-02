package upgrades_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

func TestFlatRetirementLayout(t *testing.T) {
	names := []string{"authz", "devgas", "feeibc", "feegrant", "08-wasm", "capability", "ibc", "icacontroller", "icahost", "transfer", "crisis", "oracle"}
	stores := append(slices.Clone(names), "bank")
	u := upgrades.NewVanillaUpgrade("v3.0.0")
	u.FlatStore = &upgrades.FlatActivation{ChainIDs: []string{"test"}, Stores: stores}
	u.StoreUpgrades.Deleted = names
	require.NoError(t, u.ValidateFlatLayout(stores))
	for _, change := range []types.StoreUpgrades{
		{}, {Deleted: names[:3]}, {Deleted: append(slices.Clone(names), "bank")},
		{Deleted: []string{"authz", "devgas", "feeibc", "bank"}},
		{Deleted: names, Added: []string{"extra"}},
		{Deleted: names, Renamed: []types.StoreRename{{OldKey: "bank", NewKey: "new"}}},
	} {
		bad := u
		bad.StoreUpgrades = change
		require.Error(t, bad.ValidateFlatLayout(stores))
	}
	u.UpgradeName = "other"
	require.Error(t, u.ValidateFlatLayout(stores))
}
