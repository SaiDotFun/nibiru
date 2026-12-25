package flatshadow

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/cosmos/iavl"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/tempfile"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// The stopped application, never the handoff file, supplies the switch height.
func authorizeActivation(dir string, source stoppedApp, u *upgrades.Upgrade) (int64, error) {
	if source.last.Version == 0 {
		return 0, nil
	}
	h := source.last.Version
	var done int64
	plan, err := readPlan(source.db, h, u.UpgradeName, &done)
	if err != nil {
		return 0, fmt.Errorf("read latest upgrade state at %d: %w", h, err)
	}
	if done != 0 {
		h = done - 1
		plan, err = planAt(source.db, h)
		if err != nil {
			return 0, fmt.Errorf("missing retained IAVL state before completed upgrade %d: %w", done, err)
		}
		if plan.Name != u.UpgradeName || plan.Height != done {
			return 0, fmt.Errorf("no matching committed plan before completed upgrade %d", done)
		}
	}
	// Older binaries can clear a skipped plan without a completion record.
	// Search only retained history for that case. A recorded completion above
	// always requires its exact source, even when that source has been pruned.
	for plan.Name != u.UpgradeName || plan.Height != h+1 {
		h--
		if h == 0 {
			return 0, nil
		}
		// A snapshot restore starts with a single rootmulti commit. Missing
		// older metadata ends the optional search, never a required lookup.
		present, err := source.db.Has([]byte(fmt.Sprintf("s/%d", h)))
		if err != nil {
			return 0, err
		}
		if !present {
			return 0, nil
		}
		plan, err = planAt(source.db, h)
		if errors.Is(err, iavl.ErrVersionDoesNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, fmt.Errorf("read prior upgrade state at %d: %w", h, err)
		}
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
