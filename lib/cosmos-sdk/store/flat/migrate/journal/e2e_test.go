//go:build pebbledb

package journal_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math/rand"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/capture"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// node runs the real app on IAVL. Its journal and its flat copy live on a disk
// that forgets everything unsynced when the power is cut.
type node struct {
	t    *testing.T
	db   dbm.DB // the IAVL application database, durable at every commit
	home string
	app  *app.NibiruApp
	peer *app.NibiruApp // after the switch, the same app on the flat copy
	rng  *rand.Rand

	disk    *vfs.MemFS
	journal *journal.Journal
	flat    *dbm.PebbleDB

	now    time.Time
	parent []byte
}

func newNode(t *testing.T) *node {
	n := &node{
		t: t, db: dbm.NewMemDB(), home: t.TempDir(), rng: rand.New(rand.NewSource(1)),
		disk: vfs.NewStrictMem(), now: time.Now().UTC(),
	}
	require.NoError(t, n.disk.MkdirAll("/flat.db", 0o755))
	root, err := n.disk.OpenDir("/")
	require.NoError(t, err)
	require.NoError(t, root.Sync())
	require.NoError(t, root.Close())
	n.open()
	n.attach()

	gen := n.app.DefaultGenesis()
	gen[epochs.ModuleName] = n.app.AppCodec().MustMarshalJSON(epochs.DefaultGenesisFromTime(n.now))
	testapp.SetDefaultSudoGenesis(gen)
	gen, err = testapp.GenesisStateWithSingleValidator(n.app.AppCodec(), gen)
	require.NoError(t, err)
	state, err := json.Marshal(gen)
	require.NoError(t, err)
	n.app.InitChain(abci.RequestInitChain{
		Time: n.now, ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: state,
	})
	return n
}

func (n *node) open() {
	var err error
	n.journal, err = journal.Open("/journal", &pebble.Options{FS: n.disk})
	require.NoError(n.t, err)
	// A small memtable makes flushes happen in the middle of a stage.
	n.flat, err = dbm.NewPebbleDBWithOpts("flat", "/", &pebble.Options{FS: n.disk, MemTableSize: 64 << 10})
	require.NoError(n.t, err)
	n.app = app.NewNibiruApp(log.NewNopLogger(), n.db, nil, true, sims.AppOptionsMap{flags.FlagHome: n.home})
}

func (n *node) attach() {
	require.NoError(n.t, capture.Attach(n.app.BaseApp, n.journal))
}

// powerCut loses all unsynced data, restarts the node and recovers the journal.
func (n *node) powerCut() {
	n.t.Helper()
	n.disk.SetIgnoreSyncs(true)
	require.NoError(n.t, n.journal.Close())
	require.NoError(n.t, n.flat.Close())
	n.disk.ResetToSyncedState()
	n.disk.SetIgnoreSyncs(false)
	n.open()
	done, err := live.Completed(n.flat)
	require.NoError(n.t, err)
	var imported types.CommitID
	if done != nil {
		imported = types.CommitID{Version: done.Height, Hash: done.AppHash}
	}
	require.NoError(n.t, n.journal.Recover(n.source().LastCommitID(), imported, n.flatHeight()))
	n.attach()
}

// flatHeight is the flat copy's height, or 0 before Adopt.
func (n *node) flatHeight() int64 {
	raw, err := n.flat.Get(history.LatestKey())
	require.NoError(n.t, err)
	if raw == nil {
		return 0
	}
	return int64(binary.BigEndian.Uint64(raw))
}

func (n *node) source() *rootmulti.Store { return n.app.CommitMultiStore().(*rootmulti.Store) }

// keys are the persistent stores in name order.
func (n *node) keys() []types.StoreKey {
	var keys []types.StoreKey
	for _, key := range n.source().StoreKeysByName() {
		if n.source().GetCommitKVStore(key).GetStoreType() == types.StoreTypeIAVL {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b types.StoreKey) int {
		if a.Name() < b.Name() {
			return -1
		}
		return 1
	})
	return keys
}

// block runs one block of the app, and the same block on the peer. Every store
// also gets random writes, deletes and empty values under a prefix that no
// module uses.
func (n *node) block() {
	n.t.Helper()
	h := n.app.LastBlockHeight() + 1
	n.now = n.now.Add(time.Hour) // epoch hooks run, so mint writes too
	hash := binary.BigEndian.AppendUint64(make([]byte, 24), uint64(h))
	header := tmproto.Header{
		Height: h, Time: n.now, AppHash: n.app.LastCommitID().Hash,
		LastBlockId: tmproto.BlockID{Hash: n.parent},
	}
	type write struct{ key, value []byte } // a nil value deletes
	writes := map[string][]write{}
	for _, key := range n.keys() {
		for range 6 {
			w := write{key: []byte{0xff, 0xfe, 0x00, byte(n.rng.Intn(12))}}
			switch n.rng.Intn(3) {
			case 0:
			case 1:
				w.value = []byte{}
			default:
				w.value = binary.BigEndian.AppendUint64(nil, n.rng.Uint64())
			}
			writes[key.Name()] = append(writes[key.Name()], w)
		}
	}
	run := func(a *app.NibiruApp) *abci.ResponseFinalizeBlock {
		res, err := a.ABCIServer().FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Height: h, Time: n.now, Hash: hash, Header: &header,
		})
		require.NoError(n.t, err)
		ctx := a.NewContext(false, header)
		byName := a.CommitMultiStore().(interface {
			StoreKeysByName() map[string]types.StoreKey
		}).StoreKeysByName()
		for _, key := range n.keys() {
			store := ctx.KVStore(byName[key.Name()])
			for _, w := range writes[key.Name()] {
				if w.value == nil {
					store.Delete(w.key)
				} else {
					store.Set(w.key, w.value)
				}
			}
		}
		_, err = a.ABCIServer().Commit(context.Background(), &abci.RequestCommit{})
		require.NoError(n.t, err)
		return res
	}
	want := run(n.app)
	if n.peer != nil {
		got := run(n.peer)
		require.Equal(n.t, want.Events, got.Events, "height %d", h)
		require.Equal(n.t, want.ValidatorUpdates, got.ValidatorUpdates, "height %d", h)
		require.Equal(n.t, want.ConsensusParamUpdates, got.ConsensusParamUpdates, "height %d", h)
	}
	require.NoError(n.t, n.journal.Err())
	n.parent = hash
}

func (n *node) blocks(count int) {
	n.t.Helper()
	for range count {
		n.block()
	}
}

// importLive runs f until it has reported cutAt subtrees of a phase, or to the
// end if cutAt is 0. The app commits blocks while the import runs.
func (n *node) importLive(height int64, phase string, cutAt int) (*live.Result, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls, cut := 0, false
	return live.Import(ctx, n.db, n.flat, live.Options{Height: height, Workers: 2, Progress: func(p live.Progress) {
		if cut {
			return
		}
		if calls++; calls%16 == 0 {
			n.block()
		}
		if p.Phase == phase {
			if cutAt--; cutAt == 0 {
				cut = true
				n.disk.SetIgnoreSyncs(true)
				cancel()
			}
		}
	}})
}

func (n *node) openFlat() *multi.Store {
	n.t.Helper()
	store := multi.NewStore(n.flat.DB(), log.NewNopLogger())
	for _, key := range n.keys() {
		store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	}
	require.NoError(n.t, store.LoadLatestVersion())
	return store
}

// killedTarget stops the replay around its at-th commit.
type killedTarget struct {
	*multi.Store
	at     int
	how    string
	disk   *vfs.MemFS
	cancel func()
}

func (k *killedTarget) Commit() types.CommitID {
	if k.at--; k.at != 0 {
		return k.Store.Commit()
	}
	defer k.cancel()
	switch k.how {
	case "before the commit":
		panic("killed")
	case "commit not synced":
		k.disk.SetIgnoreSyncs(true)
	}
	return k.Store.Commit()
}

// requireSame compares every record of every store, and the block time, at each
// height from first to the tip. It also recomputes the flat hash of the tip.
func (n *node) requireSame(store *multi.Store, first int64) {
	n.t.Helper()
	tip := n.app.LastBlockHeight()
	require.Equal(n.t, tip, store.LastCommitID().Version)
	total := 0
	for h := first; h <= tip; h++ {
		want, err := n.source().CacheMultiStoreWithVersion(h)
		require.NoError(n.t, err)
		got, err := store.CacheMultiStoreWithVersion(h)
		require.NoError(n.t, err)
		wantInfo, err := n.source().GetCommitInfo(h)
		require.NoError(n.t, err)
		gotInfo, err := store.GetCommitInfo(h)
		require.NoError(n.t, err)
		require.True(n.t, wantInfo.Timestamp.Equal(gotInfo.Timestamp), "block time at %d", h)
		require.False(n.t, gotInfo.Timestamp.IsZero())

		hashes := map[string][]byte{}
		for _, info := range gotInfo.StoreInfos {
			hashes[info.Name] = info.CommitId.Hash
		}
		require.Len(n.t, hashes, len(n.keys()))
		for _, key := range n.keys() {
			var sum lthash.Summary
			a, b := want.GetKVStore(key).Iterator(nil, nil), got.GetKVStore(store.StoreKeysByName()[key.Name()]).Iterator(nil, nil)
			for ; a.Valid(); a.Next() {
				require.True(n.t, b.Valid(), "height %d: flat %s lacks %X", h, key.Name(), a.Key())
				require.Equal(n.t, a.Key(), b.Key(), "height %d, store %s", h, key.Name())
				require.Equal(n.t, len(a.Value()), len(b.Value()), "height %d, %s/%X", h, key.Name(), a.Key())
				require.Equal(n.t, string(a.Value()), string(b.Value()), "height %d, %s/%X", h, key.Name(), a.Key())
				sum.Add(key.Name(), b.Key(), b.Value())
				b.Next()
				total++
			}
			require.False(n.t, b.Valid(), "height %d: flat %s has an extra record", h, key.Name())
			require.NoError(n.t, a.Close())
			require.NoError(n.t, b.Close())
			hash := sum.Checksum()
			require.Equal(n.t, hash[:], hashes[key.Name()], "height %d: summary of %s", h, key.Name())
		}
	}
	require.Positive(n.t, total)
	n.t.Logf("compared %d records in %d stores at heights %d to %d", total, len(n.keys()), first, tip)
}

// TestFlatCopyOfRunningApp records blocks of the full app, imports the state of
// one height while the app goes on, adopts it, and replays the journal to the
// tip. The power is cut in every stage and the node restarted.
func TestFlatCopyOfRunningApp(t *testing.T) {
	n := newNode(t)
	n.blocks(4)
	n.powerCut() // while recording
	n.blocks(3)
	const height = 6

	for _, phase := range []string{"copy", "verify"} {
		_, err := n.importLive(height, phase, 5)
		require.Error(t, err)
		n.powerCut() // during the import
		n.blocks(1)
	}
	res, err := n.importLive(height, "", 0)
	require.NoError(t, err)
	n.powerCut() // between the import and Adopt
	done, err := live.Completed(n.flat)
	require.NoError(t, err)
	require.Equal(t, res, done)
	require.Zero(t, n.flatHeight())

	info, err := n.source().GetCommitInfo(height)
	require.NoError(t, err)
	_, err = multi.Adopt(n.flat.DB(), height, info.Timestamp)
	require.NoError(t, err)
	n.powerCut() // between Adopt and the replay
	_, err = verify.Load(n.flat.DB())
	require.ErrorIs(t, err, verify.ErrNoMark)
	mark, err := verify.Check(context.Background(), n.flat.DB(), 2)
	require.NoError(t, err)
	require.EqualValues(t, height, mark.Height)
	require.NoError(t, mark.Save(n.flat.DB()))
	n.powerCut() // after the mark is saved
	require.EqualValues(t, height, n.flatHeight())
	imported := types.CommitID{Version: done.Height, Hash: done.AppHash}

	for _, kill := range []struct {
		how      string
		progress int64 // durable commits, killed at the second one
	}{{"before the commit", 1}, {"commit not synced", 1}, {"after the commit", 2}} {
		n.blocks(1)
		before := n.flatHeight()
		ctx, cancel := context.WithCancel(context.Background())
		store := n.openFlat()
		target := &killedTarget{Store: store, at: 2, how: kill.how, disk: n.disk, cancel: cancel}
		_, err := journal.NewReplayer(n.journal, target, n.keys(), imported).CatchUp(ctx)
		require.Error(t, err, kill.how)
		require.NoError(t, store.Close())
		n.powerCut() // during the replay
		require.Equal(t, before+kill.progress, n.flatHeight(), kill.how)
	}

	catchUp := func() {
		store := n.openFlat()
		replayer := journal.NewReplayer(n.journal, store, n.keys(), imported)
		require.ErrorIs(t, replayer.Ready(n.source().LastCommitID()), journal.ErrGap)
		got, err := replayer.CatchUp(context.Background())
		require.NoError(t, err)
		require.Equal(t, n.app.LastBlockHeight(), got)
		require.NoError(t, replayer.Ready(n.source().LastCommitID()))
		n.requireSame(store, height)
		mark, err := verify.Load(n.flat.DB())
		require.NoError(t, err)
		require.NoError(t, mark.Advance(context.Background(), n.flat.DB()))
		require.Equal(t, got, mark.Height)
		require.NoError(t, mark.Save(n.flat.DB()))
		full, err := verify.Check(context.Background(), n.flat.DB(), 2)
		require.NoError(t, err)
		require.Equal(t, full, mark)
		require.NoError(t, store.Close())
	}
	catchUp()

	require.NoError(t, n.journal.Prune(n.flatHeight()))
	n.powerCut() // caught up, with an empty journal
	n.blocks(3)
	catchUp()

	// The switch. The IAVL app goes on afterwards only as the reference.
	n.blocks(2)
	last := n.source().LastCommitID()
	finish := func() error {
		store := n.openFlat()
		defer store.Close()
		return flatswitch.Finish(context.Background(), flatswitch.Copy{
			DB: n.flat.DB(), Store: store, Journal: n.journal, Keys: n.keys(), Imported: imported,
		}, n.source(), last.Version+1)
	}
	require.NoError(t, finish())
	n.powerCut() // between the switch and the first flat block
	recorded, err := flatswitch.Recorded(n.flat.DB())
	require.NoError(t, err)
	require.Equal(t, last.Version+1, recorded)

	startOnFlat := func() *multi.Store {
		// The peer needs the Wasm code files, which only one app may have open.
		home := t.TempDir() + "/home"
		require.NoError(t, os.CopyFS(home, os.DirFS(n.home)))
		store := multi.NewStore(n.flat.DB(), log.NewNopLogger())
		n.peer = app.NewNibiruApp(log.NewNopLogger(), n.flat, nil, true,
			sims.AppOptionsMap{flags.FlagHome: home},
			func(a *baseapp.BaseApp) { a.SetCMS(store) })
		return store
	}
	store := startOnFlat()
	info0 := n.peer.Info(abci.RequestInfo{})
	require.Equal(t, last.Version, info0.LastBlockHeight)
	require.Equal(t, last.Hash, info0.LastBlockAppHash)
	n.blocks(3)
	flatHash := n.peer.LastCommitID()
	require.NotEqual(t, n.app.LastCommitID().Hash, flatHash.Hash)
	n.requireSame(store, height)
	require.NoError(t, store.Close())

	n.powerCut() // after three flat blocks
	store = startOnFlat()
	require.Equal(t, flatHash, n.peer.LastCommitID())
	n.blocks(2)
	n.requireSame(store, height)
	require.NoError(t, store.Close())
}
