package upgrades

import (
	"encoding/hex"
	"fmt"

	"github.com/NibiruChain/nibiru/v2/app/keepers"
	store "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	upgrade "github.com/NibiruChain/nibiru/v2/x/upgrade"
)

// Upgrade2_27_0 retires four stores and their contract-owned module versions.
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
		addr, ok := k.UpgradeKeeper.ContractAddr(ctx)
		if !ok {
			return nil, fmt.Errorf("v2.27 requires an active x-upgrade contract")
		}
		info := k.WasmKeeper.GetContractInfo(ctx, addr)
		if info == nil {
			return nil, fmt.Errorf("missing x-upgrade contract at %s", addr)
		}
		code := k.WasmKeeper.GetCodeInfo(ctx, info.CodeID)
		if code == nil || hex.EncodeToString(code.CodeHash) != upgrade.ContractWasmV227SHA256 {
			return nil, fmt.Errorf("v2.27 requires x-upgrade checksum %s at %s, found code ID %d", upgrade.ContractWasmV227SHA256, addr, info.CodeID)
		}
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
