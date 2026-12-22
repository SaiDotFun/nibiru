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
// height, and rejects legacy state that still requires devgas cleanup.
type Handler_v2_25 struct {
	// Legacy fixtures supply the original cleanup. Current nodes no longer mount its store.
	ClearDevgas func(ctx sdk.Context) (deleted int, err error)
}

var _ HandlerImpl = Handler_v2_25{}

// Handler propagates errors and panics so a failed state write aborts the block.
func (h Handler_v2_25) Handler(mm *module.Manager, cfg module.Configurator, nibiru *keepers.PublicKeepers) upgradetypes.UpgradeHandler {
	return func(ctx sdk.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		if _, legacy := fromVM["devgas"]; legacy && h.ClearDevgas == nil {
			return nil, fmt.Errorf("v2.25.0 requires a binary with the devgas store")
		}
		versions, err := mm.RunMigrations(ctx, cfg, fromVM)
		if err != nil {
			return nil, err
		}
		nibiru.UpgradeKeeper.EnableMessageValidation(ctx)
		if h.ClearDevgas == nil {
			return versions, nil
		}
		deleted, err := h.ClearDevgas(ctx)
		if err != nil {
			return nil, fmt.Errorf("clear x/devgas state: %w", err)
		}
		ctx.Logger().Info("v2.25.0 cleared x/devgas state", "fee_shares_deleted", deleted)
		return versions, nil
	}
}
