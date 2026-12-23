//go:build pebbledb

package difftest

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// handoff moves a stopped node from its IAVL database to a flat one.
type handoff struct {
	model    *Model
	source   *CrashFS // holds the IAVL database, committed up to height
	height   int64
	iavlHash []byte   // app hash of height
	flat     [][]byte // app hash of every height on a node that was always flat
}

func newHandoff(t *testing.T, seed, height int64) handoff {
	t.Helper()
	model := NewModel(Generate(seed, Config{Blocks: int(height) + 5, Stores: 3}))
	run, _ := newCrashRun(t, flatBackend, model)
	h := handoff{model: model, source: newFS(t), height: height, flat: run.hashes}

	db, err := openPebble(h.source)
	require.NoError(t, err)
	node, err := iavlBackend.Open(db, model)
	require.NoError(t, err)
	for i := int64(0); i < height; i++ {
		h.iavlHash, err = node.RunBlock(nil)
		require.NoError(t, err)
	}
	require.NoError(t, node.Close())
	require.NoError(t, db.Close())
	return h
}

// start does what a node does on startup: finish the import, adopt it once,
// then run blocks up to the given height on the flat store.
func (h handoff) start(fs *CrashFS, until int64) error {
	db, err := openPebble(fs)
	if err != nil {
		return err
	}
	defer db.Close()
	if multi.NewStore(db.DB(), nil).LastCommitID().Version == 0 {
		source, err := openPebble(h.source)
		if err != nil {
			return err
		}
		defer source.Close()
		if _, err := live.Import(context.Background(), source, db, live.Options{Height: h.height}); err != nil {
			return fmt.Errorf("import: %w", err)
		}
		if _, err := multi.Adopt(db.DB(), h.height, time.Unix(h.height, 0)); err != nil {
			return err
		}
	}
	node, err := flatBackend.Open(db, h.model)
	if err != nil {
		return fmt.Errorf("load: %w", err)
	}
	defer node.Close()
	for next := node.Next(); next <= until; next++ {
		hash, err := node.RunBlock(nil)
		if err != nil {
			return err
		}
		if want := h.flat[next-1]; string(hash) != string(want) {
			return fmt.Errorf("height %d: flat hash %x, want %x", next, hash, want)
		}
	}
	return nil
}

// report returns the height and app hash the node would give to consensus. A
// flat database that was not adopted leaves the node on IAVL.
func (h handoff) report(fs *CrashFS, rng *rand.Rand) (id types.CommitID, adopted bool, err error) {
	db, err := openPebble(fs)
	if err != nil {
		return id, false, err
	}
	defer db.Close()
	if multi.NewStore(db.DB(), nil).LastCommitID().Version == 0 {
		source, err := openPebble(h.source)
		if err != nil {
			return id, false, err
		}
		defer source.Close()
		node, err := iavlBackend.Open(source, h.model)
		if err != nil {
			return id, false, err
		}
		return node.MS.LastCommitID(), false, node.CheckTip(rng)
	}
	node, err := flatBackend.Open(db, h.model)
	if err != nil {
		return id, true, fmt.Errorf("load: %w", err)
	}
	defer node.Close()
	if err := node.CheckTip(rng); err != nil {
		return id, true, err
	}
	return node.MS.LastCommitID(), true, node.CheckHistory(h.height, rng)
}

// check returns where a restarted node stands: "iavl", "adopted" or "flat". It
// fails if the node reports anything but the IAVL hash at the import height, or
// the flat hash at a later height up to the given one.
func (h handoff) check(fs *CrashFS, until int64, rng *rand.Rand) (stage string, err error) {
	id, adopted, err := h.report(fs, rng)
	if err != nil {
		return "", err
	}
	want := h.iavlHash
	stage = "iavl"
	if adopted {
		stage = "adopted"
	}
	if adopted && id.Version > h.height && id.Version <= until {
		stage, want = "flat", h.flat[id.Version-1]
	} else if id.Version != h.height {
		return "", fmt.Errorf("node reports height %d (adopted %t)", id.Version, adopted)
	}
	if string(id.Hash) != string(want) {
		return "", fmt.Errorf("node reports hash %x at height %d (adopted %t), want %x",
			id.Hash, id.Version, adopted, want)
	}
	return stage, nil
}

// TestHandoffCrash loses power at each sync from the start of the import to
// the first flat commit. The node must report the last IAVL height with its
// IAVL hash or the next height with its flat hash, and then finish the move.
func TestHandoffCrash(t *testing.T) {
	for seed := int64(0); seed < 3; seed++ {
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			h := newHandoff(t, seed, 7)
			stages := map[string]int{}
			for n, crashed := 1, true; crashed; n++ {
				for _, torn := range []bool{false, true} {
					rng := rand.New(rand.NewSource(seed<<32 + int64(n)))
					var tear *rand.Rand
					if torn {
						tear = rng
					}
					fs := newFS(t)
					fs.CrashAt(n, nil)
					require.NoError(t, h.start(fs, h.height+1), "sync %d", n)
					var err error
					crashed, err = fs.Restart(tear)
					require.NoError(t, err)

					stage, err := h.check(fs, h.height+1, rng)
					require.NoError(t, err, "sync %d torn %t", n, torn)
					stages[stage]++
					require.NoError(t, h.start(fs, h.model.Tip()), "sync %d torn %t", n, torn)
				}
			}
			t.Logf("node restarted on: %v", stages)
			for _, stage := range []string{"iavl", "adopted", "flat"} {
				require.NotZero(t, stages[stage], stage)
			}
		})
	}
}

// TestHandoffRollbackCrash loses power at each sync of a rollback from the flat
// tip to the import height, where the node must report the IAVL hash again.
func TestHandoffRollbackCrash(t *testing.T) {
	h := newHandoff(t, 0, 7)
	tip := h.model.Tip()
	for n, crashed := 1, true; crashed; n++ {
		rng := rand.New(rand.NewSource(int64(n)))
		fs := newFS(t)
		require.NoError(t, h.start(fs, tip))
		rollBack := func() {
			db, err := openPebble(fs)
			require.NoError(t, err)
			node, err := flatBackend.Open(db, h.model)
			require.NoError(t, err, "sync %d", n)
			require.NoError(t, node.MS.RollbackToVersion(h.height), "sync %d", n)
			require.Equal(t, types.CommitID{Version: h.height, Hash: h.iavlHash}, node.MS.LastCommitID())
			require.NoError(t, node.Close())
			require.NoError(t, db.Close())
		}
		fs.CrashAt(n, nil)
		rollBack()
		var err error
		crashed, err = fs.Restart(rng)
		require.NoError(t, err)
		_, err = h.check(fs, tip, rng)
		require.NoError(t, err, "sync %d", n)

		rollBack()
		stage, err := h.check(fs, tip, rng)
		require.NoError(t, err, "sync %d", n)
		require.Equal(t, "adopted", stage, "sync %d", n)
		require.NoError(t, h.start(fs, tip), "sync %d", n)
	}
}
