//go:build pebbledb

package flatshadow

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

func TestReplayLimitAcrossHistoryFallbacks(t *testing.T) {
	previous := trialHistoryMode
	trialHistoryMode = func() string { return "disabled" }
	defer func() { trialHistoryMode = previous }()
	n := newNode(t)
	const last = 135
	n.blocks(last)
	require.NoError(t, n.db.Close())
	n.switchDirect()
	logger := log.NewNopLogger()
	open := func(failure string) (dbm.DB, func()) {
		db, err := OpenStore(n.dir, false, logger)
		require.NoError(t, err)
		require.NoError(t, WaitForLiveCheck(t.Context(), db))
		// The same steps as openAppDB in start.go.
		both, err := WithRetainedHistory(db, n.dir)
		if failure == "open" {
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrComparisonSource)
			both = db
		} else {
			require.NoError(t, err)
		}
		if failure == "router" {
			// Make the router see the wrong height without changing IAVL on disk.
			old := both.(withFrozen)
			old.frozen = retainedSource{DB: old.frozen, height: last - 1}
			both = old
		}
		option, err := StoreOption(both, logger)
		require.NoError(t, err)
		n.app = app.NewNibiruApp(logger, both, nil, true, sims.EmptyAppOptions{}, option)
		closeStore, err := CloseStore(n.app)
		require.NoError(t, err)
		return both, func() { require.NoError(t, closeStore()); require.NoError(t, both.Close()) }
	}
	limit := func(want int64) {
		store := n.app.CommitMultiStore()
		require.False(t, store.(interface{ RetainReplayBlocks() bool }).RetainReplayBlocks())
		require.Equal(t, want, store.(interface{ ReplayBaseHeight() int64 }).ReplayBaseHeight())
	}
	both, stop := open("")
	n.blocks(1)
	raw := both.(withFrozen).raw
	require.Eventually(t, func() bool { p, err := prune.PendingComparison(raw); return err == nil && p == 0 }, time.Minute, 10*time.Millisecond)
	n.blocks(1)
	limit(last)
	stop()

	// Leave a directory at the old path but make this one open fail, even as root.
	dir := filepath.Join(n.dir, "application.db")
	require.NoError(t, os.Rename(dir, dir+".saved"))
	require.NoError(t, os.Mkdir(dir, 0700))
	_, stop = open("open")
	n.blocks(1)
	limit(last)
	stop()
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.Rename(dir+".saved", dir))

	_, stop = open("router")
	require.IsType(t, &fallbackStore{}, n.app.CommitMultiStore())
	n.blocks(1)
	limit(last)
	stop()

	both, stop = open("")
	source := both.(withFrozen).worker.source
	_, err := openSource(source, logger)
	require.NoError(t, err)
	limit(last)
	require.NoError(t, source.allowDeletes(t.Context()))
	limit(0)
	stop()
	_, stop = open("")
	limit(0)
	stop()
}
