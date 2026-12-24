package upgrades_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
)

func TestUpgrade2_27_0Provisional(t *testing.T) {
	plan := upgrades.Upgrade2_27_0
	require.Equal(t, "v2.27.0", plan.UpgradeName)
	require.IsType(t, upgrades.Handler_v2_27{}, plan.Handler)
	for _, registered := range upgrades.AllUpgrades {
		require.NotEqual(t, plan.UpgradeName, registered.UpgradeName)
	}

	handler := upgrades.Handler_v2_27{}
	names := handler.RetiredStoreNames()
	require.ElementsMatch(t, []string{"authz", "devgas", "feeibc", "feegrant"}, names)
	require.Equal(t, names, plan.StoreUpgrades.Deleted)
	names[0] = "changed"
	require.Equal(t, handler.RetiredStoreNames(), plan.StoreUpgrades.Deleted)
	require.NotContains(t, plan.StoreUpgrades.Deleted, "changed")
}
