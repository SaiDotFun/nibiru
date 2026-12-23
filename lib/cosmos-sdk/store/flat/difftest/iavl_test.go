//go:build pebbledb

package difftest

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var iavlBackend = Backend{
	Name: "iavl",
	New: func(db dbm.DB) types.CommitMultiStore {
		return rootmulti.NewStore(db, log.NewNopLogger())
	},
	SkipAbsentStores: true,
	SeparateCommits:  true,
}

// backends lists every implementation that must pass the same tests.
var backends = []Backend{iavlBackend}

// openPebble uses small limits so that flushes, log rotations and compactions
// happen within a short script.
func openPebble(fs *CrashFS) (*dbm.PebbleDB, error) {
	return dbm.NewPebbleDBWithOpts("application", "/data", &pebble.Options{
		FS:                    fs,
		MemTableSize:          64 << 10,
		L0CompactionThreshold: 2,
		Logger:                quietLogger{},
	})
}

func newFS(t *testing.T) *CrashFS {
	t.Helper()
	fs, err := NewCrashFS("/data/application.db")
	require.NoError(t, err)
	return fs
}

type quietLogger struct{}

func (quietLogger) Infof(string, ...interface{}) {}

func (quietLogger) Fatalf(format string, args ...interface{}) { panic(fmt.Sprintf(format, args...)) }

// runScript runs all blocks with restarts and full comparison, and returns the
// app hash of each height and the writes the listeners saw.
func runScript(t *testing.T, b Backend, model *Model, rng *rand.Rand) ([][]byte, map[string][]types.StoreKVPair) {
	t.Helper()
	fs := newFS(t)
	db, err := openPebble(fs)
	require.NoError(t, err)
	node, err := b.Open(db, model)
	require.NoError(t, err)

	var hashes [][]byte
	writes := map[string][]types.StoreKVPair{}
	collect := func() {
		for name, w := range node.Writes {
			writes[name] = append(writes[name], w...)
		}
	}
	first := model.Script.InitialHeight
	for h := first; h <= model.Tip(); h++ {
		block := model.Block(h)
		if block.Restart || block.Upgrades != nil {
			collect()
			last := node.MS.LastCommitID()
			require.NoError(t, db.Close())
			db, err = openPebble(fs)
			require.NoError(t, err)
			node, err = b.Open(db, model)
			require.NoError(t, err, "reopen before height %d", h)
			require.Equal(t, last, node.MS.LastCommitID(), "reopen before height %d", h)
			if block.Upgrades == nil {
				require.NoError(t, node.CheckTip(rng))
			}
		}
		hash, err := node.RunBlock(rng)
		require.NoError(t, err)
		hashes = append(hashes, hash)
		if h%8 == 0 {
			require.NoError(t, node.CheckHistory(first, rng))
		}
	}
	require.NoError(t, node.CheckHistory(first, rng))
	collect()
	require.NoError(t, db.Close())
	return hashes, writes
}

func TestDifferential(t *testing.T) {
	for seed := int64(0); seed < 12; seed++ {
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			t.Parallel()
			model := NewModel(Generate(seed, Config{
				Blocks: 30, Stores: 4, Upgrades: seed%2 == 1, InitialHeight: 1 + 100*(seed%3),
			}))
			var writes map[string][]types.StoreKVPair
			for _, b := range backends {
				_, got := runScript(t, b, model, rand.New(rand.NewSource(seed)))
				if writes != nil {
					require.Equal(t, writes, got, "%s listeners differ", b.Name)
				}
				writes = got
			}
		})
	}
}
