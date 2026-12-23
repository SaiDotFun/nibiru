package app

import (
	"fmt"

	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/docs/statik"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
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
			app.SetStoreLoader(upgradetypes.UpgradeStoreLoader(upgradeInfo.Height, &u.StoreUpgrades))
		}
	}
}
