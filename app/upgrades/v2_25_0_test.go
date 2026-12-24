package upgrades_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/app/wasmext"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	devgas "github.com/NibiruChain/nibiru/v2/x/devgas/v1"
	"github.com/NibiruChain/nibiru/v2/x/devgas/v1/legacytest"
	devgastypes "github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
)

func TestUpgrade2_25_0(t *testing.T) {
	deps := evmtest.NewTestDeps()
	ctx := deps.Ctx()
	legacy, ctx := legacytest.Attach(deps.App, ctx)
	k := legacy.DevGasKeeper

	params := devgastypes.DefaultParams()
	params.EnableFeeShare = true
	k.ModuleParams.Set(ctx, params)

	withdrawer := testutil.NewAccAddress().String()
	var contracts []sdk.AccAddress
	for range 12 {
		contract := testutil.NewAccAddress()
		contracts = append(contracts, contract)
		k.SetFeeShare(ctx, devgastypes.FeeShare{
			ContractAddress:   contract.String(),
			DeployerAddress:   testutil.NewAccAddress().String(),
			WithdrawerAddress: withdrawer,
		})
	}
	require.Len(t, devgas.ExportGenesis(ctx, k).FeeShare, len(contracts))
	require.True(t, k.GetParams(ctx).EnableFeeShare)
	versionsBefore := deps.App.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NotContains(t, versionsBefore, devgastypes.ModuleName)

	upgradeKeeper := deps.App.UpgradeKeeper
	plan := upgradetypes.Plan{Name: upgrades.Upgrade2_25_0.UpgradeName, Height: ctx.BlockHeight()}
	next := ctx.WithBlockHeight(plan.Height + 1)
	require.False(t, upgradeKeeper.MessageValidationActive(next))

	upgrade := upgrades.Handler_v2_25{ClearDevgas: k.ClearFeeShareState}
	handler := upgrade.Handler(deps.App.ModuleManager, deps.App.Configurator(), &deps.App.PublicKeepers)
	upgradeKeeper.SetUpgradeHandler(plan.Name, handler)
	upgradeKeeper.ApplyUpgrade(ctx, plan)

	require.Equal(t, plan.Height, upgradeKeeper.GetDoneHeight(ctx, plan.Name))
	require.False(t, upgradeKeeper.MessageValidationActive(ctx))
	require.True(t, upgradeKeeper.MessageValidationActive(next))

	for _, contract := range contracts {
		require.False(t, k.IsFeeShareRegistered(ctx, contract))
	}
	genesis := devgas.ExportGenesis(ctx, k)
	require.Empty(t, genesis.FeeShare)
	require.NoError(t, genesis.Validate())

	wantParams := params.Sanitize()
	wantParams.EnableFeeShare = false
	require.Equal(t, wantParams, k.GetParams(ctx))

	require.Equal(t, versionsBefore, deps.App.UpgradeKeeper.GetModuleVersionMap(ctx))

	replayed, err := handler(ctx, plan, versionsBefore)
	require.NoError(t, err)
	require.Empty(t, devgas.ExportGenesis(ctx, k).FeeShare)
	require.Equal(t, wantParams, k.GetParams(ctx))
	require.Equal(t, versionsBefore, replayed)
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
	upgrade := upgrades.Handler_v2_25{
		ClearDevgas: func(sdk.Context) (int, error) {
			t.Fatal("x/devgas cleanup ran after migration failed")
			return 0, nil
		},
	}
	plan := upgradetypes.Plan{Name: upgrades.Upgrade2_25_0.UpgradeName, Height: ctx.BlockHeight()}
	// RunMigrations rejects a nil configurator before changing state.
	handler := upgrade.Handler(deps.App.ModuleManager, nil, &deps.App.PublicKeepers)
	versions, err := handler(ctx, plan, deps.App.UpgradeKeeper.GetModuleVersionMap(ctx))
	require.ErrorIs(t, err, sdkerrors.ErrInvalidType)
	require.Nil(t, versions)
	require.False(t, deps.App.UpgradeKeeper.MessageValidationActive(ctx.WithBlockHeight(plan.Height+1)))
}

// TestUpgrade2_25_0CleanupFailureFailsUpgrade checks that a failed x/devgas
// cleanup fails the upgrade and that the handler recovers no panic. Either
// outcome makes x/upgrade abort the block, so a node with a local store
// failure halts and does not continue with state that other nodes deleted.
func TestUpgrade2_25_0CleanupFailureFailsUpgrade(t *testing.T) {
	t.Run("a returned error fails the upgrade", func(t *testing.T) {
		deps := evmtest.NewTestDeps()
		errCleanup := errors.New("store read failed")
		upgrade := upgrades.Upgrade2_25_0
		upgrade.Handler = upgrades.Handler_v2_25{
			ClearDevgas: func(sdk.Context) (int, error) { return 0, errCleanup },
		}
		err := deps.RunUpgrade(upgrade)
		require.ErrorIs(t, err, errCleanup)
		require.ErrorContains(t, err, "clear x/devgas state")
	})

	t.Run("a panic propagates", func(t *testing.T) {
		deps := evmtest.NewTestDeps()
		upgrade := upgrades.Upgrade2_25_0
		upgrade.Handler = upgrades.Handler_v2_25{
			ClearDevgas: func(sdk.Context) (int, error) { panic("iavl: database error") },
		}
		require.PanicsWithValue(t, "iavl: database error", func() {
			_ = deps.RunUpgrade(upgrade)
		})
	})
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
