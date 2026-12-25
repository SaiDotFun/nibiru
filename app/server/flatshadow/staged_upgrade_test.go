//go:build pebbledb && nibiru_flat_staged

package flatshadow

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

func TestSwitchAndAPlannedUpgrade(t *testing.T) {
	setTime(t, &statusEvery, 10*time.Millisecond)
	for _, tc := range []struct {
		name    string
		plan    upgradetypes.Plan
		refused bool
	}{
		{name: "none"},
		{name: "at the switch", plan: upgradetypes.Plan{Name: "v9", Height: switchAt}, refused: true},
		{name: "after the switch", plan: upgradetypes.Plan{Name: "v9", Height: switchAt + 1}},
		{name: "at a time without a height", plan: upgradetypes.Plan{Name: "v9", Time: time.Now().AddDate(1, 0, 0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNode(t)
			n.blocks(2)
			if tc.plan.Name != "" {
				n.schedule(tc.plan)
			}
			n.blocks(1)
			plan, err := committedPlan(n.db)
			require.NoError(t, err)
			ctx := sdk.NewContext(n.app.CommitMultiStore().CacheMultiStore(), tmproto.Header{Height: n.height, Time: n.time}, false, log.NewNopLogger())
			want, _ := n.app.UpgradeKeeper.GetUpgradePlan(ctx)
			require.Equal(t, want, plan)

			s := n.start()
			n.blocks(1)
			if tc.refused { // long before the switch
				n.waitForStatus(false, `upgrade "v9" runs at height 8; choose a later height`)
			} else {
				n.waitForStatus(true, "")
			}
			n.blocks(switchAt - 1 - 4)
			n.stopCaughtUp(s)
			require.NoError(t, n.db.Close())
			if !tc.refused {
				n.requireSwitch()
				return
			}

			// A node without a copy or the file has the same state, and so the same answer.
			other := n.in(t.TempDir())
			require.NoError(t, os.CopyFS(filepath.Join(other.dir, "application.db"), os.DirFS(filepath.Join(n.dir, "application.db"))))
			flat, first := choose(n.dir, switchAt)
			require.ErrorContains(t, first, "choose a later height")
			require.False(t, flat)
			flat, err = choose(other.dir, switchAt)
			require.EqualError(t, err, first.Error())
			require.False(t, flat)
			require.NoFileExists(t, filepath.Join(other.dir, ownedFile), "nothing is recorded")

			for _, dir := range []string{n.dir, other.dir} {
				flat, err = choose(dir, switchAt+2)
				require.NoError(t, err)
				require.False(t, flat, "a later height leaves the node on IAVL")
			}
		})
	}
}

// The status repeats its last answer while reads of the plan fail.
func TestPlannedRepeatsTheLastAnswer(t *testing.T) {
	plan, err := committedPlan(dbm.NewMemDB())
	require.NoError(t, err)
	require.Zero(t, plan)
	failed := os.ErrNotExist
	s := &Shadow{}
	require.NoError(t, s.planned(nil))
	require.NoError(t, s.planned(failed), "the last answer")
	require.ErrorIs(t, s.planned(errUpgradePlanned), errUpgradePlanned)
	require.ErrorIs(t, s.planned(failed), errUpgradePlanned, "the last answer")
	s.planReadAt = time.Now().Add(-2 * statusStale)
	require.Equal(t, failed, s.planned(failed), "reads keep failing")
}
