package app

import (
	"fmt"

	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/docs/statik"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var Upgrades = upgrades.AllUpgrades

func (app *NibiruApp) setupUpgrades() {
	app.setUpgradeHandlers()
	app.setUpgradeStoreLoaders()
}

func (app *NibiruApp) setUpgradeHandlers() {
	for _, u := range Upgrades {
		handler := u.Handler.Handler(
			app.ModuleManager,
			app.Configurator(),
			&app.PublicKeepers,
		)
		app.UpgradeKeeper.SetUpgradeHandler(u.UpgradeName, handler)
		if u.UpgradeName == upgrades.Upgrade2_23_0.UpgradeName {
			// Testnet has already completed v2.22.0. The downgrade check
			// must recognize that historical name. Both names use this one
			// implementation; mainnet upgrades directly from v2.21 to v2.23.
			app.UpgradeKeeper.SetUpgradeHandler("v2.22.0", handler)
		}
	}
}

func (app *NibiruApp) setUpgradeStoreLoaders() {
	upgradeInfo, err := app.UpgradeKeeper.ReadUpgradeInfoFromDisk()
	if err != nil {
		panic(fmt.Sprintf("failed to read upgrade info from disk: %s", err.Error()))
	}

	if app.UpgradeKeeper.IsSkipHeight(upgradeInfo.Height) {
		return
	}

	for _, u := range Upgrades {
		if upgradeInfo.Name == u.UpgradeName {
			app.SetStoreLoader(deletingStoreLoader(upgradeInfo.Height, &u.StoreUpgrades, app.keys))
		}
	}
}

// deletingStoreLoader is upgradetypes.UpgradeStoreLoader, except that at the
// upgrade height it first mounts deleted stores this binary no longer mounts
// and the last commit still holds. rootmulti deletes only mounted stores, and
// mounting one on any other load, or one an earlier upgrade already deleted,
// would bring it back empty and fail the load or change the app hash.
func deletingStoreLoader(
	height int64, upgrades *storetypes.StoreUpgrades, mounted map[string]*storetypes.KVStoreKey,
) baseapp.StoreLoader {
	loader := upgradetypes.UpgradeStoreLoader(height, upgrades)
	return func(ms storetypes.CommitMultiStore) error {
		last := ms.LastCommitID().Version
		if height != last+1 || len(upgrades.Deleted) == 0 {
			return loader(ms)
		}
		infos, ok := ms.(interface {
			GetCommitInfo(int64) (*storetypes.CommitInfo, error)
		})
		if !ok {
			return fmt.Errorf("store loader for deletions needs commit info, got %T", ms)
		}
		info, err := infos.GetCommitInfo(last)
		if err != nil {
			return fmt.Errorf("read commit info at %d: %w", last, err)
		}
		committed := map[string]bool{}
		for _, si := range info.StoreInfos {
			committed[si.Name] = true
		}
		for _, name := range upgrades.Deleted {
			if _, ok := mounted[name]; !ok && committed[name] {
				ms.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
			}
		}
		return loader(ms)
	}
}
