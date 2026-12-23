package capture

import (
	"errors"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// smallApp is a BaseApp with the named IAVL stores and one transient store.
// Every block writes its height to "last" in each store.
type smallApp struct {
	*baseapp.BaseApp
	keys []types.StoreKey
}

func newSmallApp(t testing.TB, db dbm.DB, upgrades *types.StoreUpgrades, stores ...string) smallApp {
	t.Helper()
	a := smallApp{BaseApp: baseapp.NewBaseApp("small", log.NewNopLogger(), db, nil)}
	for _, name := range stores {
		key := types.NewKVStoreKey(name)
		a.keys = append(a.keys, key)
		a.MountStores(key)
	}
	a.MountStores(types.NewTransientStoreKey("transient"))
	if upgrades != nil {
		a.SetStoreLoader(func(ms sdk.CommitMultiStore) error {
			return ms.LoadLatestVersionAndUpgrade(upgrades)
		})
	}
	require.NoError(t, a.LoadLatestVersion())
	return a
}

func (a smallApp) begin() sdk.Context {
	header := tmproto.Header{Height: a.LastBlockHeight() + 1}
	a.BeginBlock(sdk.RequestBeginBlock{Header: header, Hash: []byte{1}})
	return a.NewContext(false, header)
}

func (a smallApp) runBlock() {
	ctx := a.begin()
	for _, key := range a.keys {
		ctx.KVStore(key).Set([]byte("last"), []byte{byte(ctx.BlockHeight())})
	}
	a.Commit()
}

type recorder struct {
	entries []journal.Entry
	fail    error // returned by Append
	calls   int
	stopped error // reported to Fail
}

func (r *recorder) Fail(err error) { r.stopped = err }

func (r *recorder) Append(e journal.Entry) error {
	r.calls++
	if r.fail != nil {
		return r.fail
	}
	r.entries = append(r.entries, e)
	return nil
}

func TestEntryHoldsFinalWrites(t *testing.T) {
	a := newSmallApp(t, dbm.NewMemDB(), nil, "b", "a")
	var r recorder
	err := Attach(a.BaseApp, &r)
	require.NoError(t, err)

	ctx := a.begin()
	store := ctx.KVStore(a.keys[0])
	store.Set([]byte("k2"), []byte("first"))
	store.Set([]byte("k2"), []byte("final"))
	store.Set([]byte("empty"), []byte{})
	store.Delete([]byte("k1"))
	reverted, _ := ctx.CacheContext()
	reverted.KVStore(a.keys[0]).Set([]byte("reverted"), []byte("x"))
	root := a.Commit().Data

	require.NoError(t, r.stopped)
	require.Len(t, r.entries, 1)
	require.Equal(t, root, r.entries[0].Root)
	require.Equal(t, []byte{1}, r.entries[0].BlockHash)
	require.Equal(t, []journal.StoreWrites{
		{Store: "a"},
		{Store: "b", Writes: []journal.Write{
			{Key: []byte("empty"), New: flat.Value{Present: true, Bytes: []byte{}}},
			{Key: []byte("k1")},
			{Key: []byte("k2"), New: flat.Value{Present: true, Bytes: []byte("final")}},
		}},
	}, r.entries[0].Stores)

	a.begin()
	a.Commit()
	require.Len(t, r.entries, 2, "a block without writes still has an entry")
	require.Equal(t, []journal.StoreWrites{{Store: "a"}, {Store: "b"}}, r.entries[1].Stores)
}

func TestStoreUpgradesAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		upgrades types.StoreUpgrades
		stores   []string
		atCommit bool
	}{
		"added":   {types.StoreUpgrades{Added: []string{"c"}}, []string{"a", "b", "c"}, false},
		"renamed": {types.StoreUpgrades{Renamed: []types.StoreRename{{OldKey: "b", NewKey: "c"}}}, []string{"a", "c"}, false},
		"dropped": {types.StoreUpgrades{Deleted: []string{"b"}}, []string{"a"}, false},
		"deleted": {types.StoreUpgrades{Deleted: []string{"b"}}, []string{"a", "b"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			db := dbm.NewMemDB()
			newSmallApp(t, db, nil, "a", "b").runBlock()

			a := newSmallApp(t, db, &tc.upgrades, tc.stores...)
			var r recorder
			err := Attach(a.BaseApp, &r)
			if !tc.atCommit {
				require.ErrorIs(t, err, ErrStoresChanged)
				return
			}
			require.NoError(t, err)
			a.keys = a.keys[:1]
			a.runBlock()
			require.ErrorIs(t, r.stopped, ErrStoresChanged)
			require.Zero(t, r.calls)
		})
	}

	db := dbm.NewMemDB()
	newSmallApp(t, db, nil, "a", "b").runBlock()
	err := Attach(newSmallApp(t, db, nil, "a", "b").BaseApp, &recorder{})
	require.NoError(t, err, "a plain restart is fine")
}

// Older binaries listed memory stores in the commit info, without a version.
func TestAttachAfterABlockOfAnOlderBinary(t *testing.T) {
	db := dbm.NewMemDB()
	newSmallApp(t, db, nil, "a", "b").runBlock()
	raw, err := db.Get([]byte("s/1"))
	require.NoError(t, err)
	var info types.CommitInfo
	require.NoError(t, info.Unmarshal(raw))
	info.StoreInfos = append(info.StoreInfos, types.StoreInfo{Name: "mem_capability"})
	raw, err = info.Marshal()
	require.NoError(t, err)
	require.NoError(t, db.Set([]byte("s/1"), raw))

	a := newSmallApp(t, db, nil, "a", "b")
	var r recorder
	require.NoError(t, Attach(a.BaseApp, &r))
	a.runBlock()
	require.NoError(t, r.stopped)
	require.Len(t, r.entries, 1)
}

func TestSinkFailureStopsCaptureNotTheApp(t *testing.T) {
	a := newSmallApp(t, dbm.NewMemDB(), nil, "a")
	r := recorder{fail: errors.New("disk full")}
	err := Attach(a.BaseApp, &r)
	require.NoError(t, err)
	for range 3 {
		a.runBlock()
	}
	require.EqualValues(t, 3, a.LastBlockHeight())
	require.ErrorIs(t, r.stopped, r.fail)
	require.Equal(t, 1, r.calls, "nothing may follow a missing block")
}

func TestAttachMidBlockIsRefused(t *testing.T) {
	a := newSmallApp(t, dbm.NewMemDB(), nil, "a")
	ctx := a.begin()
	var r recorder
	err := Attach(a.BaseApp, &r)
	require.NoError(t, err)
	ctx.KVStore(a.keys[0]).Set([]byte("k"), []byte("v"))
	a.Commit()
	require.ErrorIs(t, r.stopped, ErrPartialBlock)
	require.Zero(t, r.calls)
}
