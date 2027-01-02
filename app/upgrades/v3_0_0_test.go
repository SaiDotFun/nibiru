package upgrades_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
)

func TestUpgrade3_0_0Registered(t *testing.T) {
	plan := upgrades.Upgrade3_0_0
	require.Equal(t, "v3.0.0", plan.UpgradeName)
	require.IsType(t, upgrades.Handler_v3_0{}, plan.Handler)
	require.Contains(t, upgrades.AllUpgrades, plan)

	require.Equal(t, []string{"cataclysm-1", "nibiru-testnet-2"}, plan.FlatStore.ChainIDs)
	require.Len(t, plan.FlatStore.Stores, 28)
	for _, u := range upgrades.AllUpgrades {
		require.NotContains(t, []string{"v2.26.0", "v2.27.0", "x-mint-wasm"}, u.UpgradeName)
	}
	for _, chain := range plan.FlatStore.ChainIDs {
		entry, err := upgrades.FlatUpgrade(chain)
		require.NoError(t, err)
		require.Equal(t, &plan, entry)
	}
	handler := upgrades.Handler_v3_0{}
	require.ElementsMatch(t, []string{"authz", "devgas", "feeibc", "feegrant", "08-wasm", "capability", "ibc", "interchainaccounts", "transfer", "crisis", "oracle"}, handler.RetiredModuleNames())
	names := handler.RetiredStoreNames()
	require.ElementsMatch(t, []string{"authz", "devgas", "feeibc", "feegrant", "08-wasm", "capability", "ibc", "icacontroller", "icahost", "transfer", "crisis", "oracle"}, names)
	require.Equal(t, names, plan.StoreUpgrades.Deleted)
	names[0] = "changed"
	require.Equal(t, handler.RetiredStoreNames(), plan.StoreUpgrades.Deleted)
	require.NotContains(t, plan.StoreUpgrades.Deleted, "changed")
}
