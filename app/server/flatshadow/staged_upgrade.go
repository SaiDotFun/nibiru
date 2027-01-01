//go:build nibiru_flat_staged

package flatshadow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

var errUpgradePlanned = errors.New("a chain upgrade is planned")

// refuseUpgrade fails if a chain upgrade is planned at height. Its changes to the
// set of stores are not tested together with a switch. The state in appDB gives
// every node the same answer. The file exists only on a node that has tried to
// run the block.
func (s *Shadow) refuseUpgrade(appDB dbm.DB, height int64) error {
	if height == 0 { // no switch, and also the height of an empty plan
		return nil
	}
	plan, err := committedPlan(appDB)
	if err != nil {
		return fmt.Errorf("read the upgrade plan: %w", err)
	}
	if plan.Height != height {
		raw, err := os.ReadFile(filepath.Join(s.dataDir, upgradetypes.UpgradeInfoFilename))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		plan = upgradetypes.Plan{}
		if err := json.Unmarshal(raw, &plan); err != nil {
			return fmt.Errorf("%s: %w", upgradetypes.UpgradeInfoFilename, err)
		}
	}
	if plan.Height == height {
		return fmt.Errorf("--%s: %w: upgrade %q runs at height %d; choose a later height, the same on all validators",
			SwitchFlag, errUpgradePlanned, plan.Name, height)
	}
	return nil
}

// planned takes the answer of refuseUpgrade for the status of a running node,
// which can prune the height that is being read. If the read failed, it repeats
// the last answer, unless reads keep failing.
func (s *Shadow) planned(err error) error {
	if err == nil || errors.Is(err, errUpgradePlanned) {
		s.lastPlan, s.planReadAt = err, time.Now()
	} else if time.Since(s.planReadAt) < statusStale {
		return s.lastPlan
	}
	return err
}

// committedPlan returns the planned chain upgrade in the last committed state of
// an application.db, or a zero plan. It only reads, also beside a running node.
// It is GetUpgradePlan of x/upgrade/keeper without an application and its Wasm VM.
// shortcut: reads the contract's record directly, change it when a migration of
// the contract moves the record.
func committedPlan(db dbm.DB) (plan upgradetypes.Plan, err error) {
	height := rootmulti.GetLatestVersion(db)
	if height == 0 {
		return plan, nil
	}
	return planAt(db, height)
}
