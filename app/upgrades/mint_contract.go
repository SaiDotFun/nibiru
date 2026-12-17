package upgrades

import (
	"fmt"

	"github.com/NibiruChain/nibiru/v2/app/keepers"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// UpgradeMintWasm enables the mint contract at the scheduled upgrade height.
var UpgradeMintWasm = Upgrade{UpgradeName: "x-mint-wasm", Handler: mintWasmHandler{}}

type mintWasmHandler struct{}

func (mintWasmHandler) Handler(mm *module.Manager, cfg module.Configurator, nibiru *keepers.PublicKeepers) upgradetypes.UpgradeHandler {
	return func(ctx sdk.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		versions, err := mm.RunMigrations(ctx, cfg, fromVM)
		if err != nil {
			return nil, err
		}
		if err := nibiru.InflationKeeper.ActivateContract(ctx, &nibiru.WasmKeeper); err != nil {
			return nil, fmt.Errorf("activate x-mint: %w", err)
		}
		return versions, nil
	}
}
