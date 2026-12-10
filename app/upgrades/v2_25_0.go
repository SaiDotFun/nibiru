package upgrades

import (
	"fmt"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"

	"github.com/NibiruChain/nibiru/v2/app/keepers"
)

var Upgrade2_25_0 = Upgrade{UpgradeName: "v2.25.0", Handler: Handler_v2_25{}}

// Handler_v2_25 runs module migrations, records the message validation upgrade
// height, and clears the state of the retired x/devgas module.
type Handler_v2_25 struct {
	// ClearDevgas replaces the x/devgas cleanup in tests. Nil selects keeper
	// method ClearFeeShareState.
	ClearDevgas func(ctx sdk.Context) (deleted int, err error)
}

var _ HandlerImpl = Handler_v2_25{}

// Handler propagates errors and panics so a failed state write aborts the block.
func (h Handler_v2_25) Handler(mm *module.Manager, cfg module.Configurator, nibiru *keepers.PublicKeepers) upgradetypes.UpgradeHandler {
	return func(ctx sdk.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		versions, err := mm.RunMigrations(ctx, cfg, fromVM)
		if err != nil {
			return nil, err
		}
		nibiru.UpgradeKeeper.EnableMessageValidation(ctx)
		clearDevgas := nibiru.DevGasKeeper.ClearFeeShareState
		if h.ClearDevgas != nil {
			clearDevgas = h.ClearDevgas
		}
		deleted, err := clearDevgas(ctx)
		if err != nil {
			return nil, fmt.Errorf("clear x/devgas state: %w", err)
		}
		ctx.Logger().Info("v2.25.0 cleared x/devgas state", "fee_shares_deleted", deleted)
		return versions, nil
	}
}
