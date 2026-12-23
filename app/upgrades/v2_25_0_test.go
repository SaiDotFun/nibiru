package upgrades_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/app/wasmext"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	devgastypes "github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
)

func TestUpgrade2_25_0(t *testing.T) {
	deps := evmtest.NewTestDeps()
	ctx := deps.Ctx()
	upgradeKeeper := deps.App.UpgradeKeeper
	versionsBefore := upgradeKeeper.GetModuleVersionMap(ctx)

	plan := upgradetypes.Plan{Name: upgrades.Upgrade2_25_0.UpgradeName, Height: ctx.BlockHeight()}
	next := ctx.WithBlockHeight(plan.Height + 1)
	require.False(t, upgradeKeeper.MessageValidationActive(next))

	upgradeKeeper.ApplyUpgrade(ctx, plan)

	require.Equal(t, plan.Height, upgradeKeeper.GetDoneHeight(ctx, plan.Name))
	require.False(t, upgradeKeeper.MessageValidationActive(ctx))
	require.True(t, upgradeKeeper.MessageValidationActive(next))
	// The upgrade bumps no module consensus version.
	require.Equal(t, versionsBefore, upgradeKeeper.GetModuleVersionMap(ctx))
}

// TestUpgrade2_25_0Registered checks that the app registers the handler
// under the plan name governance will use and that the upgrade changes no
// store keys.
func TestUpgrade2_25_0Registered(t *testing.T) {
	deps := evmtest.NewTestDeps()
	require.Equal(t, "v2.25.0", upgrades.Upgrade2_25_0.UpgradeName)
	require.True(t, deps.App.UpgradeKeeper.HasHandler("v2.25.0"))
	require.Empty(t, upgrades.Upgrade2_25_0.StoreUpgrades.Added)
	require.Empty(t, upgrades.Upgrade2_25_0.StoreUpgrades.Renamed)
	require.Empty(t, upgrades.Upgrade2_25_0.StoreUpgrades.Deleted)
}

func TestUpgrade2_25_0MigrationFailureFailsUpgrade(t *testing.T) {
	deps := evmtest.NewTestDeps()
	ctx := deps.Ctx()
	plan := upgradetypes.Plan{Name: upgrades.Upgrade2_25_0.UpgradeName, Height: ctx.BlockHeight()}
	// RunMigrations rejects a nil configurator before changing state.
	handler := upgrades.Handler_v2_25{}.Handler(deps.App.ModuleManager, nil, &deps.App.PublicKeepers)
	versions, err := handler(ctx, plan, deps.App.UpgradeKeeper.GetModuleVersionMap(ctx))
	require.ErrorIs(t, err, sdkerrors.ErrInvalidType)
	require.Nil(t, versions)
	require.False(t, deps.App.UpgradeKeeper.MessageValidationActive(ctx.WithBlockHeight(plan.Height+1)))
}

func TestDevgasRetired(t *testing.T) {
	deps := evmtest.NewTestDeps()
	a, ctx := deps.App, deps.Ctx()
	require.NotContains(t, a.DefaultGenesis(), devgastypes.ModuleName)
	require.NotContains(t, a.ModuleManager.Modules, devgastypes.ModuleName)
	for _, key := range a.GetStoreKeys() {
		require.NotEqual(t, devgastypes.StoreKey, key.Name())
	}
	require.Nil(t, a.MsgServiceRouter().Handler(&devgastypes.MsgRegisterFeeShare{}))
	for _, method := range devgastypes.GrpcQueryServiceDesc().Methods {
		path := "/nibiru.devgas.v1.Query/" + method.MethodName
		require.Nil(t, a.GRPCQueryRouter().Route(path))
		require.NotContains(t, wasmext.WasmAcceptedStargateQueries(), path)
	}
	vm := a.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NotContains(t, vm, devgastypes.ModuleName)
	vm[devgastypes.ModuleName] = 1
	handler := upgrades.Upgrade2_25_0.Handler.Handler(a.ModuleManager, a.Configurator(), &a.PublicKeepers)
	_, err := handler(ctx, upgradetypes.Plan{}, vm)
	require.ErrorContains(t, err, "requires a binary with the devgas store")
	require.False(t, a.UpgradeKeeper.MessageValidationActive(ctx.WithBlockHeight(ctx.BlockHeight()+1)))
}
