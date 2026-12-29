//go:build pebbledb

package flatshadow

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlprune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
)

// Stop at worker boundaries so a pruning pass can finish before the next
// range is chosen, regardless of how fast the test disk is.
type pruningSteps struct {
	log.Logger
	start, published, audit pruningGate
}

type pruningGate chan struct{}

// Shutdown also releases workers that the test has already resumed.
func (g pruningGate) resume() {
	select {
	case <-g:
	default:
		close(g)
	}
}

func (s pruningSteps) Info(msg string, _ ...any) {
	switch msg {
	case "flat history started":
		<-s.start
	case "flat history published":
		<-s.published
	case "flat comparison started":
		<-s.audit
	}
}

// Each block advances time by an hour. The half-hour epoch changes every
// block and is independent of the app hash recorded in staking headers.
func pruningEpoch(n *node, h int64) epochs.EpochInfo {
	n.t.Helper()
	ctx, err := n.app.CreateQueryContext(h, false)
	require.NoError(n.t, err, "height %d", h)
	info, err := n.app.EpochsKeeper.GetEpochInfo(ctx, epochs.ThirtyMinuteEpochID)
	require.NoError(n.t, err)
	return info
}

type pruningNode struct {
	node
	db    withFrozen
	steps pruningSteps
	want  []epochs.EpochInfo
	hash  []byte
	stop  func()
}

// Copy the stopped chain at U-1. Run the original on IAVL through the
// last test height with the same block times and inputs as the flat node.
func pruningChain(t *testing.T) pruningNode {
	ref := newNode(t)
	ref.blocks(89)
	require.NoError(t, ref.db.Close())
	seed := *ref
	seed.dir = t.TempDir()
	require.NoError(t, os.CopyFS(seed.dir, os.DirFS(ref.dir)))
	require.NoError(t, os.CopyFS(filepath.Join(seed.dir, "data", "wasm"), os.DirFS("data/wasm")))
	seed.openDB()
	logger := log.NewNopLogger()
	source, err := openSource(seed.db, logger)
	require.NoError(t, err)
	chooser := newChooser(seed.dir, logger)
	require.NoError(t, chooser.claim())
	require.NoError(t, chooser.rebuild(t.Context(), seed.db, source, true))
	require.NoError(t, chooser.finish(t.Context(), source, 90, true))
	require.NoError(t, seed.db.Close())

	ref.openDB()
	ref.app = app.NewNibiruApp(logger, ref.db, nil, true, sims.EmptyAppOptions{})
	ref.blocks(21)
	want := make([]epochs.EpochInfo, ref.height+1)
	for h := int64(1); h <= ref.height; h++ {
		want[h] = pruningEpoch(ref, h)
		if h > 1 {
			require.NotEqual(t, want[h-1], want[h])
		}
	}
	require.NoError(t, ref.db.Close())
	return pruningNode{node: seed, want: want, hash: source.last.Hash}
}

func (n *pruningNode) open(opts pruningtypes.PruningOptions) {
	t := n.t
	t.Helper()
	logger := log.NewNopLogger()
	raw, err := OpenStore(n.dir, false, logger)
	require.NoError(t, err)
	both, err := WithHistoryRate(raw, n.dir, 1_000_000)
	require.NoError(t, err)
	n.db = both.(withFrozen)
	n.steps = pruningSteps{logger, make(chan struct{}), make(chan struct{}), make(chan struct{})}
	option, err := StoreOption(n.db, n.steps)
	require.NoError(t, err)
	n.app = app.NewNibiruApp(logger, n.db, nil, true, sims.AppOptionsMap{flags.FlagHome: n.dir}, option, baseapp.SetPruning(opts))
	closeStore, err := CloseStore(n.app)
	require.NoError(t, err)
	n.stop = sync.OnceFunc(func() {
		if n.db.worker.cancel != nil {
			n.db.worker.cancel()
		}
		n.steps.start.resume()
		n.steps.published.resume()
		n.steps.audit.resume()
		require.NoError(t, closeStore())
		require.NoError(t, n.db.Close())
	})
	t.Cleanup(n.stop)
}

const pruningTimeout = time.Minute

func (n *pruningNode) advance(tip, cutoff int64) {
	n.t.Helper()
	n.blocks(int(tip - n.height))
	require.EventuallyWithT(n.t, func(c *assert.CollectT) {
		got, err := prune.Cutoff(n.db.raw)
		assert.NoError(c, err, "last cutoff %d at tip %d", got, tip)
		assert.Equal(c, cutoff, got, "cutoff at tip %d", tip)
	}, pruningTimeout, 10*time.Millisecond)
}

func (n *pruningNode) oldest(height int64) {
	n.t.Helper()
	require.EventuallyWithT(n.t, func(c *assert.CollectT) {
		got, found, err := backfill.Oldest(n.db.raw)
		assert.NoError(c, err, "last backfill height %d", got)
		assert.True(c, found)
		assert.Equal(c, height, got, "oldest backfilled height")
	}, pruningTimeout, 10*time.Millisecond)
}

func (n *pruningNode) check(cutoff int64) {
	t := n.t
	t.Helper()
	for h := int64(1); h <= n.height; h++ {
		if h < cutoff {
			_, err := n.app.CreateQueryContext(h, false)
			require.ErrorContains(t, err, flat.ErrPruned.Error(), "height %d", h)
		} else {
			require.Equal(t, n.want[h], pruningEpoch(&n.node, h), "height %d", h)
		}
	}
}

// Let the audit finish only after checking the history it held on disk.
func (n *pruningNode) finish(copied, cutoff int64) {
	t := n.t
	t.Helper()
	path := filepath.Join(n.dir, "application.db")
	n.steps.start.resume()
	n.steps.published.resume()
	n.oldest(copied)
	pending, err := prune.PendingComparison(n.db.raw)
	require.NoError(t, err)
	require.EqualValues(t, 89, pending)
	require.DirExists(t, path)
	n.check(cutoff)
	n.steps.audit.resume()
	select {
	case <-n.db.worker.done:
	case <-time.After(pruningTimeout):
		oldest, found, err := backfill.Oldest(n.db.raw)
		t.Fatalf("history worker still running at tip %d, oldest %d (found %t), error %v", n.height, oldest, found, err)
	}
	passed, err := prune.ComparisonPassed(n.db.raw, 89, n.hash)
	require.NoError(t, err)
	require.True(t, passed)
	require.NoDirExists(t, path)
	require.NoDirExists(t, filepath.Join(n.dir, releasedName))
	n.oldest(copied)
	// Every copied height writes commit info. A late copy below the
	// cutoff would put that key back after pruning already removed it.
	for h := int64(1); h < copied; h++ {
		found, err := n.db.Has(history.CommitInfoKey(h))
		require.NoError(t, err)
		require.False(t, found, "copied expired height %d", h)
	}
	n.check(cutoff)
}

func TestPruningLimit(t *testing.T) {
	previous, poll := engine, releasePoll
	t.Cleanup(func() { engine, releasePoll = previous, poll })
	releasePoll = 5 * time.Millisecond
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			engine = backend
			testPruningLimit(t, pruningChain(t))
		})
	}
}

func testPruningLimit(t *testing.T, seed pruningNode) {
	keep := func(count uint64) pruningtypes.PruningOptions { return pruningtypes.NewCustomPruningOptions(count, 10) }
	// App startup registers a process-wide codec. Only the scenarios for
	// one engine run together, each with a private copy of the stopped seed.
	var openMu sync.Mutex
	open := func(n *pruningNode, opts pruningtypes.PruningOptions) {
		openMu.Lock()
		defer openMu.Unlock()
		n.open(opts)
	}
	start := func(t *testing.T, opts pruningtypes.PruningOptions) *pruningNode {
		t.Helper()
		t.Parallel()
		n := seed
		n.t, n.dir = t, t.TempDir()
		require.NoError(t, os.CopyFS(n.dir, os.DirFS(seed.dir)))
		open(&n, opts)
		return &n
	}
	for _, tc := range []struct {
		name   string
		opts   pruningtypes.PruningOptions
		cutoff int64
	}{
		{"archive", pruningtypes.NewPruningOptions(pruningtypes.PruningNothing), 0},
		{"long", keep(200), 0},
		{"short", keep(4), 86},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := start(t, tc.opts)
			n.advance(90, tc.cutoff)
			n.finish(max(tc.cutoff, 1), tc.cutoff)
		})
	}

	// Pause between ranges. The first 64 heights take coverage from 89
	// to 25, with heights 10 through 24 still on IAVL.
	firstRange := func(t *testing.T) *pruningNode {
		n := start(t, keep(80))
		n.advance(90, 10)
		n.steps.start.resume()
		n.oldest(25)
		root, err := iavlprune.OldestRoot(n.db.worker.source)
		require.NoError(t, err)
		require.EqualValues(t, 10, root)
		return n
	}
	t.Run("moving", func(t *testing.T) {
		n := firstRange(t)
		n.advance(100, 20)
		n.finish(20, 20)
	})

	restart := func(t *testing.T, count uint64) *pruningNode {
		n := firstRange(t)
		n.stop()
		open(n, keep(count))
		// Before the next pruning pass, the reopened node still owes every
		// height from 10, including those that the new setting will expire.
		n.check(10)
		runtime.GC() // Let cleanup release the IAVL views opened by check.
		n.oldest(25)
		return n
	}
	t.Run("fewer", func(t *testing.T) {
		n := restart(t, 4)
		n.advance(100, 89)
		n.finish(25, 89)
		n.advance(110, 106)
		n.check(106)
	})
	t.Run("more", func(t *testing.T) {
		n := restart(t, 200)
		n.advance(100, 10)
		n.finish(10, 10)
	})
	t.Run("audit", func(t *testing.T) {
		n := start(t, keep(4))
		n.advance(90, 86)
		n.steps.start.resume()
		n.steps.published.resume()
		n.oldest(86)
		n.advance(100, 89) // would be 96 without the pending audit
		n.finish(86, 89)
		n.advance(110, 106)
		n.check(106)
	})
	t.Run("snapshot", func(t *testing.T) {
		n := start(t, keep(4))
		cms := n.app.CommitMultiStore()
		cms.SetSnapshotInterval(90)
		n.advance(90, 86)
		n.finish(86, 86)
		n.advance(100, 90)
		n.check(90)
		// Export the held height and let the snapshot manager release it.
		snaps, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
		require.NoError(t, err)
		manager := snapshots.NewManager(snaps, snapshottypes.NewSnapshotOptions(90, 2), cms, nil, log.NewNopLogger())
		defer manager.Close()
		_, err = manager.Create(90)
		require.NoError(t, err)
		n.advance(110, 106)
		n.check(106)
	})
}
