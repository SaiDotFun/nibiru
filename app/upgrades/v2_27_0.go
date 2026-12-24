package upgrades

import (
	"fmt"

	"github.com/NibiruChain/nibiru/v2/app/keepers"
	store "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// Upgrade2_27_0 is provisional. Keep it out of AllUpgrades until activation.
var Upgrade2_27_0 = Upgrade{
	UpgradeName: "v2.27.0",
	Handler:     Handler_v2_27{},
	StoreUpgrades: store.StoreUpgrades{
		Deleted: Handler_v2_27{}.RetiredStoreNames(),
	},
}

// Handler_v2_27 runs standard migrations after the loader detaches the stores.
type Handler_v2_27 struct{}

// Handler removes only the version records reviewed for this upgrade.
// Each of these module names happens to equal its store name.
func (h Handler_v2_27) Handler(mm *module.Manager, cfg module.Configurator, k *keepers.PublicKeepers) upgradetypes.UpgradeHandler {
	return func(ctx sdk.Context, _ upgradetypes.Plan, from module.VersionMap) (module.VersionMap, error) {
		versions, err := mm.RunMigrations(ctx, cfg, from)
		if err != nil {
			return nil, err
		}
		names := h.RetiredStoreNames()
		for _, name := range names {
			if _, live := versions[name]; live {
				return nil, fmt.Errorf("retired module %q still participates in migrations", name)
			}
		}
		// ApplyUpgrade merges versions after this handler returns. Omitting
		// an old name from that map leaves its previous record in place.
		if err := k.UpgradeKeeper.DeleteModuleVersions(ctx, names); err != nil {
			return nil, err
		}
		return versions, nil
	}
}

// RetiredStoreNames returns a fresh slice so plan edits cannot change the
// expected layout. Old databases may still contain these prefixes.
func (Handler_v2_27) RetiredStoreNames() []string {
	return []string{"authz", "devgas", "feeibc", "feegrant"}
}
