//go:build nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"fmt"
	"os"
	"syscall"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
)

const scheduledName = "e2e-x-upgrade-next"

func init() {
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
	return authorizeActivation(dir, source, u)
}
