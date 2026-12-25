package flatshadow

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/tempfile"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// The stopped application, never the handoff file, supplies the switch height.
func authorizeActivation(dir string, source stoppedApp, u *upgrades.Upgrade) (int64, error) {
	// A predecessor that skipped U may have cleared the plan. Only a plan
	// still present at its own U-1 is authoritative, even after cancellation.
	// shortcut: scan retained versions on this isolated chain until the
	// production upgrade supplies a pinned height or a schedule index.
	for h := source.last.Version; h > 0; h-- {
		plan, err := planAt(source.db, h)
		if err != nil {
			return 0, fmt.Errorf("cannot establish scheduled state at IAVL height %d: %w", h, err)
		}
		if plan.Name != u.UpgradeName || plan.Height != h+1 {
			continue
		}
		if err := plan.ValidateBasic(); err != nil {
			return 0, err
		}

		info, err := source.GetCommitInfo(h)
		if err != nil {
			return 0, err
		}
		var names []string
		for _, entry := range info.StoreInfos {
			names = append(names, entry.Name)
		}
		if err := u.ValidateFlatLayout(names); err != nil {
			return 0, err
		}
		raw, err := json.Marshal(plan)
		if err != nil {
			return 0, err
		}
		if err := tempfile.WriteFileAtomic(filepath.Join(dir, upgradetypes.UpgradeInfoFilename), raw, 0600); err != nil {
			return 0, err
		}
		if err := syncDir(dir); err != nil {
			return 0, err
		}
		return plan.Height, nil
	}
	return 0, nil
}
