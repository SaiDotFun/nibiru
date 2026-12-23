package upgrades

import (
	"fmt"

	"github.com/NibiruChain/nibiru/v2/app/keepers"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

// UpgradeLeafContracts moves sudo, epochs, mint and tokenfactory into their
// contracts in one block. Either all four activate or nothing changes.
var UpgradeLeafContracts = Upgrade{UpgradeName: "x-leaf-wasm", Handler: leafContractsHandler{}}

type leafContractsHandler struct{}

func (leafContractsHandler) Handler(mm *module.Manager, cfg module.Configurator, nibiru *keepers.PublicKeepers) upgradetypes.UpgradeHandler {
	return func(ctx sdk.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		versions, err := mm.RunMigrations(ctx, cfg, fromVM)
		if err != nil {
			return nil, err
		}
		cache, commit := ctx.CacheContext()
		checkSudo, err := nibiru.SudoKeeper.ActivationCheck(cache)
		if err != nil {
			return nil, fmt.Errorf("snapshot x/sudo: %w", err)
		}
		err = xcontract.ActivateAll(cache,
			nibiru.SudoKeeper.Contract(),
			nibiru.EpochsKeeper.Contract(),
			nibiru.InflationKeeper.Contract(),
			nibiru.TokenFactoryKeeper.Contract(),
		)
		if err != nil {
			return nil, fmt.Errorf("activate leaf contracts: %w", err)
		}
		if err := checkSudo(cache); err != nil {
			return nil, err
		}
		if err := nibiru.TokenFactoryKeeper.GrantContract(cache); err != nil {
			return nil, fmt.Errorf("grant x-tokenfactory: %w", err)
		}
		commit()
		return versions, nil
	}
}
