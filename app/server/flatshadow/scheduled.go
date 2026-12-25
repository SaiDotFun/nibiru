//go:build nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/tempfile"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

const scheduledName = "e2e-x-upgrade-next"

func init() {
	scheduled = authorize
	if step := os.Getenv("NIBIRU_UPGRADE_INTERRUPT"); step != "" {
		atStep = func(now string) {
			if step == now {
				fmt.Fprintln(os.Stderr, "interrupt flat upgrade:", now)
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			}
		}
	}
}

// The stopped application, never the handoff file, supplies the switch height.
func authorize(dir string, source stoppedApp, skipped []int) (int64, error) {
	plan, err := committedPlan(source.db)
	if err != nil {
		return 0, err
	}
	due := plan.Name == scheduledName && plan.Height == source.last.Version+1
	path := filepath.Join(dir, upgradetypes.UpgradeInfoFilename)
	raw, err := os.ReadFile(path)
	if due && (err == nil || os.IsNotExist(err)) {
		if err := plan.ValidateBasic(); err != nil {
			return 0, err
		}
		// A crash can leave the local handoff missing or stale. Restore it
		// from the committed plan before the store loader reads it.
		var local upgradetypes.Plan
		if json.Unmarshal(raw, &local) != nil || local != plan {
			raw, err = json.Marshal(plan)
			if err != nil {
				return 0, err
			}
			if err := tempfile.WriteFileAtomic(path, raw, 0600); err != nil {
				return 0, err
			}
			if err := syncDir(dir); err != nil {
				return 0, err
			}
			raw, err = os.ReadFile(path)
		}
	}
	if os.IsNotExist(err) && !due {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read scheduled handoff: %w", err)
	}
	var file upgradetypes.Plan
	if err := json.Unmarshal(raw, &file); err != nil {
		return 0, err
	}
	if !due && file.Name != scheduledName {
		return 0, nil
	}
	if err := file.ValidateBasic(); err != nil {
		return 0, err
	}
	if !due || file.Name != plan.Name || file.Height != plan.Height || file.Info != plan.Info {
		return 0, fmt.Errorf("flat upgrade requires matching committed plan and handoff at %d", source.last.Version+1)
	}
	if slices.Contains(skipped, int(plan.Height)) {
		return 0, fmt.Errorf("cannot skip flat upgrade at %d", plan.Height)
	}
	for _, u := range upgrades.AllUpgrades {
		if u.UpgradeName != plan.Name {
			continue
		}
		changes := u.StoreUpgrades
		if len(changes.Added)+len(changes.Deleted)+len(changes.Renamed) != 0 {
			return 0, fmt.Errorf("cannot change stores during flat upgrade")
		}
		info, err := source.GetCommitInfo(source.last.Version)
		if err != nil {
			return 0, err
		}
		var names []string
		for _, entry := range info.StoreInfos {
			names = append(names, entry.Name)
		}
		slices.Sort(names)
		// Pin the exact fixture layout so a changed binary requires a new rehearsal.
		const layout = "08-wasm acc bank capability consensus crisis distribution epochs evidence evm gov ibc icacontroller icahost inflation oracle params slashing staking sudo tokenfactory transfer upgrade wasm"
		if !slices.Equal(names, strings.Fields(layout)) {
			return 0, fmt.Errorf("flat upgrade requires the post-retirement stores, got %q", names)
		}
		return plan.Height, nil
	}
	return 0, fmt.Errorf("missing handler for %s", plan.Name)
}
