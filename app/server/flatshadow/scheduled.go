//go:build nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"fmt"
	"os"

	"slices"
	"strings"
	"syscall"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"

	"github.com/NibiruChain/nibiru/v2/x/upgrade/keeper"
)

const scheduledName = keeper.MandatoryFlatPlan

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
func authorize(_ string, source stoppedApp, _ []int) (int64, error) {
	plan, err := committedPlan(source.db)
	if err != nil {
		return 0, err
	}
	if plan.Name != scheduledName || plan.Height != source.last.Version+1 {
		return 0, nil
	}
	if err := plan.ValidateBasic(); err != nil {
		return 0, err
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
