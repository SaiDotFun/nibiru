//go:build nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	dbm "github.com/cometbft/cometbft-db"
)

const scheduledName = "e2e-x-upgrade-next"

func init() {
	trialHistoryMode = func() string { return os.Getenv("NIBIRU_BACKFILL_MODE") }
	if step := os.Getenv("NIBIRU_UPGRADE_INTERRUPT"); step != "" {
		atStep = func(now string) {
			if step == now {
				fmt.Fprintln(os.Stderr, "interrupt flat upgrade:", now)
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			}
		}
	}
}

func authorize(dir string, source stoppedApp, _ []int) (int64, error) {
	u, err := upgrades.FlatUpgrade("nibiru-localnet-0")
	if err != nil {
		return 0, err
	}
	return authorizeActivation(dir, source, u, nil)
}

func ChooseScheduled(ctx context.Context, dataDir string, stateSync bool, _ []int, openApp func() (dbm.DB, error), logger log.Logger) (bool, error) {
	return ChooseActivation(ctx, dataDir, "nibiru-localnet-0", stateSync, nil, openApp, logger, nil)
}
