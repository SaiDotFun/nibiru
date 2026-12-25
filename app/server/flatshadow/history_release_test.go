//go:build pebbledb && (!nibiru_upgrade_e2e_next || !nibiru_flat_upgrade)

package flatshadow

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

func TestReleaseHistoryAlwaysRuns(t *testing.T) {
	t.Setenv("NIBIRU_BACKFILL_MODE", "disabled")
	n := newNode(t)
	n.blocks(3)
	require.NoError(t, n.db.Close())
	switched, switchErr := choose(n.dir, n.height+1)
	require.NoError(t, switchErr)
	require.True(t, switched)
	for _, budget := range []int{0, -1, 2400} {
		db, err := OpenStore(n.dir, false, log.NewNopLogger())
		require.NoError(t, err)
		both, err := WithHistoryRate(db, n.dir, budget)
		require.NoError(t, err)
		w := both.(withFrozen).worker
		require.Empty(t, w.mode)
		if budget <= 0 {
			require.EqualValues(t, 500, w.rate)
		} else {
			require.EqualValues(t, budget, w.rate)
		}
		require.NoError(t, both.Close())
	}
}
