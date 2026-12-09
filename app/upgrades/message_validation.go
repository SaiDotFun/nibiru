package upgrades

import (
	"github.com/NibiruChain/nibiru/v2/app/keepers"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// NewMessageValidationUpgrade constructs an upgrade that runs the usual
// module migrations and schedules the new validation for the following block.
func NewMessageValidationUpgrade(name string) Upgrade {
	upgrade := NewVanillaUpgrade(name)
	upgrade.Handler = messageValidationUpgrade{}
	return upgrade
}

type messageValidationUpgrade struct{}

func (messageValidationUpgrade) Handler(
	mm *module.Manager, cfg module.Configurator, nibiru *keepers.PublicKeepers,
) upgradetypes.UpgradeHandler {
	return func(ctx sdk.Context, _ upgradetypes.Plan, fromVM module.VersionMap) (module.VersionMap, error) {
		versions, err := mm.RunMigrations(ctx, cfg, fromVM)
		if err != nil {
			return nil, err
		}
		nibiru.UpgradeKeeper.EnableMessageValidation(ctx)
		return versions, nil
	}
}
