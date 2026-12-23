package verify

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// node is a real flat multistore on disk.
type node struct {
	t     *testing.T
	dir   string
	db    *pebble.DB
	store *multi.Store
	keys  map[string]types.StoreKey
	rng   *rand.Rand
}

func newNode(t *testing.T) *node {
	n := &node{t: t, dir: t.TempDir(), rng: rand.New(rand.NewSource(1))}
	n.open(nil, "bank", "empty", "evm")
	t.Cleanup(n.close)
	return n
}

func (n *node) open(upgrades *types.StoreUpgrades, stores ...string) {
	var err error
	n.db, err = pebble.Open(n.dir+"/flat.db", &pebble.Options{})
	require.NoError(n.t, err)
	n.store = multi.NewStore(n.db, log.NewNopLogger())
	n.keys = map[string]types.StoreKey{}
	for _, name := range stores {
		n.keys[name] = types.NewKVStoreKey(name)
		n.store.MountStoreWithDB(n.keys[name], types.StoreTypeIAVL, nil)
	}
	require.NoError(n.t, n.store.LoadLatestVersionAndUpgrade(upgrades))
}

func (n *node) close() {
	require.NoError(n.t, n.store.Close())
	require.NoError(n.t, n.db.Close())
}

// commit writes a block of overwrites, inserts and deletes. Every block sets
// bank/"height", and block h sets bank/"at-h", which later blocks leave alone.
func (n *node) commit() int64 {
	height := n.store.LastCommitID().Version + 1
	bank := n.store.GetKVStore(n.keys["bank"])
	bank.Set([]byte("height"), fmt.Append(nil, height))
	bank.Set(fmt.Appendf(nil, "at-%d", height), []byte{})
	for name, key := range n.keys {
		if name == "bank" || name == "empty" {
			continue
		}
		kv := n.store.GetKVStore(key)
		for range 50 {
			k := []byte{byte(n.rng.Intn(100))}
			if n.rng.Intn(3) == 0 {
				kv.Delete(k)
			} else {
				kv.Set(k, fmt.Append(nil, n.rng.Int()))
			}
		}
	}
	n.store.SetCommitHeader(cmtproto.Header{Height: height})
	return n.store.Commit().Version
}

func (n *node) commitTo(height int64) {
	for n.store.LastCommitID().Version < height {
		n.commit()
	}
}

func (n *node) checkpoint() *Mark {
	mark, err := Checkpoint(context.Background(), n.db, n.dir, 2)
	require.NoError(n.t, err)
	require.NoDirExists(n.t, n.dir+"/flat-verify-checkpoint")
	return mark
}

func (n *node) set(key, value []byte) { require.NoError(n.t, n.db.Set(key, value, pebble.Sync)) }

func TestCheckpointThenAdvanceWhileCommitting(t *testing.T) {
	n := newNode(t)
	n.commitTo(5)
	// A killed process left a checkpoint behind.
	require.NoError(t, os.MkdirAll(n.dir+"/flat-verify-checkpoint/x", 0o755))

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				n.commit()
			}
		}
	}()
	mark := n.checkpoint()
	require.GreaterOrEqual(t, mark.Height, int64(5))
	for range 3 {
		require.NoError(t, mark.Advance(context.Background(), n.db))
	}
	close(stop)
	<-stopped

	require.NoError(t, mark.Advance(context.Background(), n.db))
	require.Equal(t, n.store.LastCommitID().Version, mark.Height)
	require.Equal(t, n.store.LastCommitID().Hash, mark.Hash)
	require.Equal(t, n.checkpoint(), mark, "advancing must equal a full check")
}

func TestMarkSurvivesARestartAndStoreUpgrades(t *testing.T) {
	n := newNode(t)
	_, err := Load(n.db)
	require.ErrorIs(t, err, ErrNoMark)
	n.commitTo(4)
	require.NoError(t, n.checkpoint().Save(n.db))
	n.commitTo(6)
	n.close()

	n.open(&types.StoreUpgrades{Added: []string{"wasm"}, Deleted: []string{"evm"}}, "bank", "empty", "wasm")
	n.commitTo(9)
	mark, err := Load(n.db)
	require.NoError(t, err)
	require.EqualValues(t, 4, mark.Height)
	require.NoError(t, mark.Advance(context.Background(), n.db))
	require.EqualValues(t, 9, mark.Height)
	require.Equal(t, n.store.LastCommitID().Hash, mark.Hash)
}

func TestCheckpointFindsDamage(t *testing.T) {
	for name, key := range map[string][]byte{
		"altered record":   flat.LiveKey("bank", []byte("height")),
		"extra record":     flat.LiveKey("empty", []byte("k")),
		"record elsewhere": flat.LiveKey("unknown", nil),
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t)
			n.commitTo(3)
			n.set(key, []byte("damaged"))
			_, err := Checkpoint(context.Background(), n.db, n.dir, 0)
			require.ErrorIs(t, err, flat.ErrCorrupt)
			require.NoDirExists(t, n.dir+"/flat-verify-checkpoint")
		})
	}
	t.Run("commit info", func(t *testing.T) {
		n := newNode(t)
		n.commitTo(3)
		older, err := get(n.db, history.CommitInfoKey(2))
		require.NoError(t, err)
		n.set(history.CommitInfoKey(3), older)
		_, err = Checkpoint(context.Background(), n.db, n.dir, 1)
		require.ErrorIs(t, err, flat.ErrCorrupt)
	})
}

func TestAdvanceStopsBeforeTheFirstWrongBlock(t *testing.T) {
	priorOf := func(key string, height int64) []byte { return flat.HistoryKey("bank", []byte(key), height) }
	for name, damage := range map[string]func(n *node){
		// Block 6 wrote this record and no later block did.
		"live record": func(n *node) { n.set(flat.LiveKey("bank", []byte("at-6")), []byte("damaged")) },
		// The state before block 7 is also the state after block 6.
		"history record": func(n *node) { n.set(priorOf("height", 7), []byte("\x01damaged")) },
		"lost change": func(n *node) {
			require.NoError(n.t, n.db.Delete(flat.ChangedKey(6, "bank", []byte("at-6")), nil))
		},
		"missing commit info": func(n *node) { require.NoError(n.t, n.db.Delete(history.CommitInfoKey(6), nil)) },
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t)
			n.commitTo(3)
			mark := n.checkpoint()
			n.commitTo(9)
			damage(n)
			for range 2 { // the mark stays usable
				err := mark.Advance(context.Background(), n.db)
				require.ErrorIs(t, err, flat.ErrCorrupt)
				require.NotErrorIs(t, err, ErrNoMark)
				require.EqualValues(t, 5, mark.Height)
			}
		})
	}
}

func TestAdvanceNeedsANewCheckpoint(t *testing.T) {
	setup := func(t *testing.T) (*node, *Mark) {
		n := newNode(t)
		n.commitTo(5)
		mark := n.checkpoint()
		n.commitTo(8)
		return n, mark
	}
	t.Run("rolled back below the mark", func(t *testing.T) {
		n, mark := setup(t)
		require.NoError(t, n.store.RollbackToVersion(4))
		require.ErrorIs(t, mark.Advance(context.Background(), n.db), ErrNoMark)
		n.commitTo(8) // other blocks at the same heights
		require.ErrorIs(t, mark.Advance(context.Background(), n.db), ErrNoMark)
		require.EqualValues(t, 5, mark.Height)
	})
	t.Run("rolled back above the mark", func(t *testing.T) {
		n, mark := setup(t)
		require.NoError(t, n.store.RollbackToVersion(6))
		n.commitTo(8)
		require.NoError(t, mark.Advance(context.Background(), n.db))
		require.EqualValues(t, 8, mark.Height)
	})
	t.Run("history pruned", func(t *testing.T) {
		n, mark := setup(t)
		n.set(flat.MetaKey("prune/cutoff"), binary.BigEndian.AppendUint64(nil, 6))
		require.ErrorIs(t, mark.Advance(context.Background(), n.db), ErrNoMark)
	})
}

func TestCanceled(t *testing.T) {
	n := newNode(t)
	n.commitTo(3)
	mark := n.checkpoint()
	n.commitTo(4)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Checkpoint(ctx, n.db, n.dir, 1)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, mark.Advance(ctx, n.db), context.Canceled)
	require.EqualValues(t, 3, mark.Height)
}
