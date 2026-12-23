//go:build pebbledb

package difftest

import (
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var flatBackend = Backend{
	Name: "flat",
	New: func(db dbm.DB) types.CommitMultiStore {
		return multi.NewStore(db.(*dbm.PebbleDB).DB(), log.NewNopLogger())
	},
}

// TestFlatHashDependsOnlyOnState writes a script's final state in one block of
// a new chain and expects the app hash the script ended with.
func TestFlatHashDependsOnlyOnState(t *testing.T) {
	for seed := int64(0); seed < 12; seed++ {
		model := NewModel(Generate(seed, Config{Blocks: 25, Stores: 4, Upgrades: true}))
		run, _ := newCrashRun(t, flatBackend, model)

		final := model.At(model.Tip())
		var tx Tx
		for _, name := range final.StoreNames() {
			for _, key := range sortedKeys(final[name]) {
				tx.Ops = append(tx.Ops, Op{Store: name, Key: key, Value: final[name][string(key)]})
			}
		}
		rand.New(rand.NewSource(seed)).Shuffle(len(tx.Ops), func(i, j int) {
			tx.Ops[i], tx.Ops[j] = tx.Ops[j], tx.Ops[i]
		})
		rebuilt, _ := newCrashRun(t, flatBackend, NewModel(Script{
			InitialHeight: 1, InitialStores: final.StoreNames(), Blocks: []Block{{Txs: []Tx{tx}}},
		}))
		require.Equal(t, run.hashes[len(run.hashes)-1], rebuilt.hashes[0], "seed %d", seed)
	}
}

// TestFlatCrashDuringRollback loses power at each sync of a rollback. The
// database must hold one whole height, and a second rollback must finish.
func TestFlatCrashDuringRollback(t *testing.T) {
	const target = 4
	for seed := int64(0); seed < 3; seed++ {
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			t.Parallel()
			model := NewModel(Generate(seed, Config{Blocks: 12, Stores: 3}))
			run, _ := newCrashRun(t, flatBackend, model)
			for n, crashed := 1, true; crashed; n++ {
				rng := rand.New(rand.NewSource(seed<<32 + int64(n)))
				fs := newFS(t)
				require.NoError(t, run.advance(fs, func(int64) {}, func([]byte) {}))

				open := func() (*Node, func()) {
					db, err := openPebble(fs)
					require.NoError(t, err)
					node, err := flatBackend.Open(db, model)
					require.NoError(t, err, "sync %d", n)
					return node, func() {
						require.NoError(t, node.Close())
						require.NoError(t, db.Close())
					}
				}
				check := func(node *Node) int64 {
					last := node.MS.LastCommitID()
					require.Equal(t, run.hashes[last.Version-1], last.Hash, "sync %d", n)
					require.NoError(t, node.CheckTip(rng), "sync %d", n)
					require.NoError(t, node.CheckHistory(1, rng), "sync %d", n)
					return last.Version
				}

				node, done := open()
				var returned, durable atomic.Bool
				fs.CrashAt(n, func() { durable.Store(returned.Load()) })
				require.NoError(t, node.MS.RollbackToVersion(target))
				returned.Store(true)
				done()
				var err error
				crashed, err = fs.Restart(rng)
				require.NoError(t, err)

				node, done = open()
				height := check(node)
				require.GreaterOrEqual(t, height, int64(target))
				if durable.Load() || !crashed {
					require.EqualValues(t, target, height, "sync %d: a finished rollback was lost", n)
				}
				require.NoError(t, node.MS.RollbackToVersion(target))
				require.EqualValues(t, target, check(node))
				done()
				require.NoError(t, run.finish(fs, target, rng), "sync %d", n)
			}
		})
	}
}
