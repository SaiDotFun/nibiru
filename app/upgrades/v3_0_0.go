package upgrades

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/NibiruChain/nibiru/v2/app/keepers"
	store "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	upgrade "github.com/NibiruChain/nibiru/v2/x/upgrade"
)

// Upgrade3_0_0 retires unused stores and the IBC stack.
var Upgrade3_0_0 = Upgrade{
	UpgradeName: "v3.0.0",
	Handler:     Handler_v3_0{},
	FlatStore: &FlatActivation{
		ChainIDs: []string{"cataclysm-1", "nibiru-testnet-2"},
		// Import the full layout before the first flat block detaches retired stores.
		Stores: strings.Fields("08-wasm acc authz bank capability consensus crisis devgas distribution epochs evidence evm feegrant feeibc gov ibc icacontroller icahost inflation oracle params slashing staking sudo tokenfactory transfer upgrade wasm"),
	},
	StoreUpgrades: store.StoreUpgrades{
		Deleted: Handler_v3_0{}.RetiredStoreNames(),
	},
}

// Handler_v3_0 runs standard migrations after the loader detaches the stores.
type Handler_v3_0 struct{}

// Handler removes only the version records reviewed for this upgrade.
func (h Handler_v3_0) Handler(mm *module.Manager, cfg module.Configurator, k *keepers.PublicKeepers) upgradetypes.UpgradeHandler {
	return func(ctx sdk.Context, _ upgradetypes.Plan, from module.VersionMap) (module.VersionMap, error) {
		addr, ok := k.UpgradeKeeper.ContractAddr(ctx)
		if !ok {
			return nil, fmt.Errorf("v3.0.0 requires an active x-upgrade contract")
		}
		info := k.WasmKeeper.GetContractInfo(ctx, addr)
		if info == nil {
			return nil, fmt.Errorf("missing x-upgrade contract at %s", addr)
		}
		code := k.WasmKeeper.GetCodeInfo(ctx, info.CodeID)
		if code == nil || hex.EncodeToString(code.CodeHash) != upgrade.ContractWasmV3SHA256 {
			return nil, fmt.Errorf("v3.0.0 requires x-upgrade checksum %s at %s, found code ID %d", upgrade.ContractWasmV3SHA256, addr, info.CodeID)
		}
		versions, err := mm.RunMigrations(ctx, cfg, from)
		if err != nil {
			return nil, err
		}
		names := h.RetiredModuleNames()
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
func (Handler_v3_0) RetiredStoreNames() []string {
	return []string{"authz", "devgas", "feeibc", "feegrant", "08-wasm", "capability", "ibc", "icacontroller", "icahost", "transfer", "crisis", "oracle"}
}

// RetiredModuleNames lists module versions. Interchain accounts owns two stores
// (icahost and icacontroller) but has one module version.
func (Handler_v3_0) RetiredModuleNames() []string {
	return []string{"authz", "devgas", "feeibc", "feegrant", "08-wasm", "capability", "ibc", "interchainaccounts", "transfer", "crisis", "oracle"}
}
