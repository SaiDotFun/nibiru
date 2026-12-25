package capture

import (
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

var switchStores = []string{"a", "b"}

// newFlatApp is newSmallApp with db as its flat main store.
func newFlatApp(t testing.TB, db *pebble.DB) (smallApp, *multi.Store) {
	t.Helper()
	store := multi.NewStore(db, log.NewNopLogger())
	a := smallApp{BaseApp: baseapp.NewBaseApp("small", log.NewNopLogger(), dbm.NewMemDB(), nil,
		func(app *baseapp.BaseApp) { app.SetCMS(store) })}
	for _, name := range switchStores {
		key := types.NewKVStoreKey(name)
		a.keys = append(a.keys, key)
		a.MountStores(key)
	}
	require.NoError(t, a.LoadLatestVersion())
	return a, store
}

// linkedBlock runs a block whose header names its parent, as the journal checks.
func linkedBlock(a smallApp) {
	writeBlock(a, func(_ int, store types.KVStore, h int64) {
		store.Set([]byte("last"), []byte{byte(h)})
		store.Set([]byte{'h', byte(h)}, []byte{})
		store.Delete([]byte{'h', byte(h - 2)})
	})
}

// writeBlock is linkedBlock with the caller's writes to each store.
func writeBlock(a smallApp, write func(i int, store types.KVStore, height int64)) {
	h := a.LastBlockHeight() + 1
	header := tmproto.Header{
		Height: h, Time: time.Unix(h, 0).UTC(), AppHash: a.LastCommitID().Hash,
	}
	if h > 1 {
		header.LastBlockId.Hash = []byte{byte(h - 1)}
	}
	a.BeginBlock(sdk.RequestBeginBlock{Header: header, Hash: []byte{byte(h)}})
	ctx := a.NewContext(false, header)
	for i, key := range a.keys {
		write(i, ctx.KVStore(key), h)
	}
	a.Commit()
}

// importInto writes the committed state of a to db, as flat/migrate/live does.
func importInto(t testing.TB, a smallApp, db *pebble.DB) {
	t.Helper()
	batch := db.NewBatch()
	defer batch.Close()
	for _, key := range a.keys {
		sum := lthash.NewBuilder(key.Name())
		it := a.CommitMultiStore().GetCommitKVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			require.NoError(t, batch.Set(flat.LiveKey(key.Name(), it.Key()), it.Value(), nil))
			require.NoError(t, sum.Add(it.Key(), it.Value()))
		}
		require.NoError(t, it.Close())
		s := sum.Summary()
		require.NoError(t, batch.Set(flat.SummaryKey(key.Name()), s[:], nil))
	}
	height := a.LastBlockHeight()
	require.NoError(t, batch.Set(flat.MetaKey("backfill/oldest"), encodeHeight(height), nil))
	setSource(t, batch, a)
	require.NoError(t, batch.Commit(pebble.Sync))
	_, err := multi.Adopt(db, height, time.Unix(height, 0).UTC())
	require.NoError(t, err)
}

func setSource(t testing.TB, batch *pebble.Batch, a smallApp) {
	t.Helper()
	info, err := a.CommitMultiStore().(source).GetCommitInfo(a.LastBlockHeight())
	require.NoError(t, err)
	value, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, batch.Set(flat.MetaKey("import/source"), value, nil))
}

func encodeHeight(h int64) []byte { return sdk.Uint64ToBigEndian(uint64(h)) }

// TestLiveSwitch imports at height 3, follows the node to height 6 and then
// starts the app on the flat store. The header at height 7 carries the IAVL
// hash of height 6, so Info must report that hash until height 7 commits.
func TestLiveSwitch(t *testing.T) {
	a := newSmallApp(t, dbm.NewMemDB(), nil, switchStores...)
	j, err := journal.Open(t.TempDir()+"/journal", nil)
	require.NoError(t, err)
	defer j.Close()
	require.NoError(t, Attach(a.BaseApp, j))
	db, err := pebble.Open(t.TempDir(), &pebble.Options{})
	require.NoError(t, err)
	defer db.Close()

	for range 3 {
		linkedBlock(a)
	}
	importInto(t, a, db)
	imported := a.LastCommitID()
	_, copied := newFlatApp(t, db)
	var keys []types.StoreKey
	for _, name := range switchStores {
		keys = append(keys, copied.StoreKeysByName()[name])
	}
	replayer := journal.NewReplayer(j, copied, keys, imported)
	for range 3 {
		linkedBlock(a)
	}
	_, err = replayer.CatchUp(t.Context())
	require.NoError(t, err)
	last := a.LastCommitID()
	require.NoError(t, copied.Close())

	info := func() (int64, []byte) {
		t.Helper()
		b, store := newFlatApp(t, db)
		defer func() { require.NoError(t, store.Close()) }()
		res := b.Info(abci.RequestInfo{})
		return res.LastBlockHeight, res.LastBlockAppHash
	}
	height, hash := info()
	require.Equal(t, last.Version, height)
	require.NotEqual(t, last.Hash, hash, "without a handoff the copy reports its own hash")

	finish := func(height int64) error {
		_, store := newFlatApp(t, db)
		defer func() { require.NoError(t, store.Close()) }()
		return flatswitch.Finish(t.Context(), flatswitch.Copy{
			DB: db, Store: store, Journal: j, Keys: keys, Imported: imported,
		}, a.CommitMultiStore().(flatswitch.Source), height)
	}
	require.ErrorIs(t, finish(6), flatswitch.ErrPassed)
	require.ErrorContains(t, finish(8), "the switch needs 7")
	height, hash = info()
	require.Equal(t, last.Version, height)
	require.NotEqual(t, last.Hash, hash, "a refused switch changes nothing")
	require.NoError(t, finish(7))
	for range 2 { // a restart before the first flat block changes nothing
		height, hash = info()
		require.Equal(t, last.Version, height)
		require.Equal(t, last.Hash, hash)
	}

	b, store := newFlatApp(t, db)
	linkedBlock(b)
	linkedBlock(a)
	first := b.LastCommitID()
	require.NotEqual(t, a.LastCommitID().Hash, first.Hash)
	for i, key := range a.keys {
		want := a.CommitMultiStore().GetCommitKVStore(key).Iterator(nil, nil)
		got := b.CommitMultiStore().GetCommitKVStore(b.keys[i]).Iterator(nil, nil)
		for ; want.Valid(); want.Next() {
			require.True(t, got.Valid())
			require.Equal(t, want.Key(), got.Key())
			require.Equal(t, want.Value(), got.Value())
			got.Next()
		}
		require.False(t, got.Valid())
		require.NoError(t, want.Close())
		require.NoError(t, got.Close())
	}
	require.NoError(t, store.Close())

	height, hash = info()
	require.EqualValues(t, 7, height)
	require.Equal(t, first.Hash, hash)
	active, closer, err := db.Get(multi.ActiveKey())
	require.NoError(t, err)
	require.Equal(t, encodeHeight(7), active)
	require.NoError(t, closer.Close())
}
