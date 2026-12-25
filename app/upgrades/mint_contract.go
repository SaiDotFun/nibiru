package upgrades

import (
	"fmt"

	"github.com/NibiruChain/nibiru/v2/app/keepers"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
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
		_, active := nibiru.InflationKeeper.ContractAddr(ctx)
		if err := nibiru.InflationKeeper.ActivateContract(ctx); err != nil {
			return nil, fmt.Errorf("activate x-mint: %w", err)
		}
		if active {
			return versions, nil
		}
		// A harvest at zero elapsed time pays nothing but stores the current day.
		// If every later call that day fails, the next day still pays it.
		day, err := nibiru.EpochsKeeper.GetEpochInfo(ctx, epochs.DayEpochID)
		if err != nil {
			return nil, fmt.Errorf("read day epoch for x-mint: %w", err)
		}
		if day.EpochCountingStarted {
			if _, err := nibiru.InflationKeeper.Harvest(ctx, day.CurrentEpoch, 0, day.Duration); err != nil {
				return nil, fmt.Errorf("start x-mint day %d: %w", day.CurrentEpoch, err)
			}
		}
		return versions, nil
	}
}
