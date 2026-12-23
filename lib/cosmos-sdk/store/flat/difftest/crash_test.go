//go:build pebbledb

package difftest

import (
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// crashRun runs a model's script and remembers the reference app hashes.
type crashRun struct {
	backend Backend
	model   *Model
	hashes  [][]byte
}

func newCrashRun(t *testing.T, b Backend, model *Model) (run crashRun, syncs int) {
	t.Helper()
	run = crashRun{backend: b, model: model}
	fs := newFS(t)
	require.NoError(t, run.advance(fs, func(int64) {}, func(hash []byte) {
		run.hashes = append(run.hashes, hash)
	}))
	require.Len(t, run.hashes, len(model.Script.Blocks))
	return run, fs.Syncs()
}

// advance opens the database, runs the remaining blocks and closes it. It
// calls committed with each height as soon as its Commit has returned.
func (r crashRun) advance(fs *CrashFS, committed func(int64), hash func([]byte)) error {
	db, err := openPebble(fs)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	node, err := r.backend.Open(db, r.model)
	if err != nil {
		return fmt.Errorf("load: %w", err)
	}
	opened := node.Next()
	for h := opened; h <= r.model.Tip(); h++ {
		if block := r.model.Block(h); h > opened && (block.Restart || block.Upgrades != nil) {
			if err := node.Close(); err != nil {
				return err
			}
			if err := db.Close(); err != nil {
				return err
			}
			if db, err = openPebble(fs); err != nil {
				return fmt.Errorf("open: %w", err)
			}
			if node, err = r.backend.Open(db, r.model); err != nil {
				return fmt.Errorf("load: %w", err)
			}
		}
		appHash, err := node.RunBlock(nil)
		if err != nil {
			return err
		}
		committed(h)
		hash(appHash)
	}
	if err := node.Close(); err != nil {
		return err
	}
	return db.Close()
}

// crashOnce crashes at the n-th sync from now, restarts, and checks that the
// database holds exactly one height: the last one whose Commit had returned,
// or the one being committed. It returns that height, and whether the crash
// happened before the script ended.
func (r crashRun) crashOnce(fs *CrashFS, n int, durable int64, rng, tear *rand.Rand) (int64, bool, error) {
	var last, acked atomic.Int64
	last.Store(durable)
	fs.CrashAt(n, func() { acked.Store(last.Load()) })
	if err := r.advance(fs, last.Store, func([]byte) {}); err != nil {
		return 0, false, fmt.Errorf("before the restart: %w", err)
	}
	crashed, err := fs.Restart(tear)
	if err != nil {
		return 0, false, err
	}
	if !crashed {
		acked.Store(last.Load())
	}

	db, err := openPebble(fs)
	if err != nil {
		return 0, crashed, fmt.Errorf("reopen: %w", err)
	}
	defer db.Close()
	ms := r.backend.New(db)
	height := ms.LastCommitID().Version
	if err := closeStore(ms); err != nil {
		return 0, crashed, err
	}
	first := r.model.Script.InitialHeight
	next := max(acked.Load()+1, first)
	if height != acked.Load() && height != next {
		return height, crashed, fmt.Errorf("reopened at height %d after Commit returned for %d", height, acked.Load())
	}
	node, err := r.backend.Open(db, r.model)
	if err != nil {
		return height, crashed, fmt.Errorf("load height %d: %w", height, err)
	}
	defer node.Close()
	if height == 0 {
		return 0, crashed, nil
	}
	want := r.hashes[height-first]
	if got := node.MS.LastCommitID(); got.Version != height || string(got.Hash) != string(want) {
		return height, crashed, fmt.Errorf("loaded %d %x, want %d %x", got.Version, got.Hash, height, want)
	}
	if height == r.model.Tip() || r.model.Block(height+1).Upgrades == nil {
		if err := node.CheckTip(rng); err != nil {
			return height, crashed, err
		}
	}
	return height, crashed, node.CheckHistory(max(first, height-2), rng)
}

// finish runs the rest of the script after a crash and checks the result.
func (r crashRun) finish(fs *CrashFS, height int64, rng *rand.Rand) error {
	next := max(height+1, r.model.Script.InitialHeight)
	index := next - r.model.Script.InitialHeight
	var mismatch error
	err := r.advance(fs, func(int64) {}, func(hash []byte) {
		if mismatch == nil && string(hash) != string(r.hashes[index]) {
			mismatch = fmt.Errorf("replayed height %d to %x, want %x",
				index+r.model.Script.InitialHeight, hash, r.hashes[index])
		}
		index++
	})
	if err != nil {
		return fmt.Errorf("replay: %w", err)
	}
	if mismatch != nil {
		return mismatch
	}
	db, err := openPebble(fs)
	if err != nil {
		return err
	}
	defer db.Close()
	node, err := r.backend.Open(db, r.model)
	if err != nil {
		return err
	}
	defer node.Close()
	if err := node.CheckTip(rng); err != nil {
		return err
	}
	return node.CheckHistory(r.model.Script.InitialHeight, rng)
}

func forEachBackend(t *testing.T, test func(t *testing.T, b Backend)) {
	for _, b := range backends {
		t.Run(b.Name, func(t *testing.T) { test(t, b) })
	}
}

// prepare returns a file system for crash tests and its committed height. A
// backend with separate commits starts after the first block.
func (r crashRun) prepare(t *testing.T) (*CrashFS, int64) {
	t.Helper()
	fs := newFS(t)
	if !r.backend.SeparateCommits {
		return fs, 0
	}
	db, err := openPebble(fs)
	require.NoError(t, err)
	node, err := r.backend.Open(db, r.model)
	require.NoError(t, err)
	_, err = node.RunBlock(nil)
	require.NoError(t, err)
	require.NoError(t, node.Close())
	require.NoError(t, db.Close())
	return fs, r.model.Script.InitialHeight
}

// TestCrashAtEverySync loses power at each sync of a script in turn, once with
// all unsynced data lost and once with part of the unsynced log kept.
func TestCrashAtEverySync(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b Backend) {
		for seed := int64(0); seed < 4; seed++ {
			t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
				t.Parallel()
				model := NewModel(Generate(seed, Config{
					Blocks: 12, Stores: 3, Upgrades: seed%2 == 1 && !b.SeparateCommits, InitialHeight: 1 + 50*(seed/2),
				}))
				run, syncs := newCrashRun(t, b, model)
				var crashes int
				for n := 1; n <= syncs; n++ {
					for _, torn := range []bool{false, true} {
						rng := rand.New(rand.NewSource(seed<<32 + int64(n)))
						var tear *rand.Rand
						if torn {
							tear = rng
						}
						fs, durable := run.prepare(t)
						height, crashed, err := run.crashOnce(fs, n, durable, rng, tear)
						require.NoError(t, err, "sync %d torn %t", n, torn)
						require.NoError(t, run.finish(fs, height, rng), "sync %d torn %t", n, torn)
						if crashed {
							crashes++
						}
					}
				}
				t.Logf("%d sync points, %d crashes", syncs, crashes)
				require.Greater(t, crashes, len(model.Script.Blocks))
			})
		}
	})
}

// TestRepeatedCrashes crashes again and again while recovering from the
// previous crash.
func TestRepeatedCrashes(t *testing.T) {
	forEachBackend(t, func(t *testing.T, b Backend) {
		for seed := int64(100); seed < 130; seed++ {
			t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
				t.Parallel()
				model := NewModel(Generate(seed, Config{Blocks: 15, Stores: 3, Upgrades: !b.SeparateCommits}))
				run, _ := newCrashRun(t, b, model)
				rng := rand.New(rand.NewSource(seed))
				fs, height := run.prepare(t)
				for i := 0; i < 8; i++ {
					got, _, err := run.crashOnce(fs, 1+rng.Intn(12), height, rng, rng)
					require.NoError(t, err, "crash %d", i)
					require.GreaterOrEqual(t, got, height, "crash %d", i)
					height = got
				}
				require.NoError(t, run.finish(fs, height, rng))
			})
		}
	})
}
