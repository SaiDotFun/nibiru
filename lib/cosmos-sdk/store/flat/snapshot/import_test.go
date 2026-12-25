//go:build pebbledb

package snapshot_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func storeKeys(a *app.NibiruApp) map[string]storetypes.StoreKey {
	return a.CommitMultiStore().(interface {
		StoreKeysByName() map[string]storetypes.StoreKey
	}).StoreKeysByName()
}

// flatFor opens a flat store on db with the stores of an app.
func flatFor(t *testing.T, a *app.NibiruApp, db *pebble.DB) *multi.Store {
	s := multi.NewStore(db, log.NewNopLogger())
	for _, key := range storeKeys(a) {
		s.MountStoreWithDB(key, a.CommitMultiStore().GetCommitKVStore(key).GetStoreType(), nil)
	}
	require.NoError(t, s.LoadLatestVersion())
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func openPebble(t *testing.T) *dbm.PebbleDB {
	db, err := dbm.NewPebbleDB("application", t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestImportedAppRestoresInAnEmptyNode takes a whole app from IAVL to flat
// records, commits on them, and restores a snapshot of that into an empty node
// with the real Wasm extension.
func TestImportedAppRestoresInAnEmptyNode(t *testing.T) {
	iavlDB := dbm.NewMemDB()
	source, _ := testapp.NewNibiruTestAppWithDB(iavlDB, app.GenesisState{})
	ctx := testapp.NewContext(source)
	deployer := wasmkeeper.NewDefaultPermissionKeeper(&source.WasmKeeper)
	added := map[uint64][]byte{}
	for _, file := range []string{"reflect.wasm", "burner.wasm", "reflect.wasm"} {
		code, err := os.ReadFile("../../../../../x/wasm/testdata/" + file)
		require.NoError(t, err)
		id, _, err := deployer.Create(ctx, sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT), code, nil)
		require.NoError(t, err)
		added[id] = code
	}
	source.Commit()
	imported := source.LastBlockHeight()

	sourceDB := openPebble(t)
	_, err := live.Import(context.Background(), iavlDB, sourceDB, live.Options{Height: imported})
	require.NoError(t, err)
	_, err = multi.Adopt(sourceDB.DB(), imported, time.Unix(1, 0))
	require.NoError(t, err)
	from := flatFor(t, source, sourceDB.DB())

	commitBlock := func(s *multi.Store, a *app.NibiruApp) storetypes.CommitID {
		height := s.LastCommitID().Version + 1
		s.SetCommitHeader(tmproto.Header{Height: height, Time: time.Unix(height, 0)})
		s.GetKVStore(storeKeys(a)["bank"]).Set([]byte("test/height"), sdk.Uint64ToBigEndian(uint64(height)))
		return s.Commit()
	}
	manager := func(s *multi.Store, a *app.NibiruApp) *snapshots.Manager {
		store, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
		require.NoError(t, err)
		m := snapshots.NewManager(store, snapshottypes.NewSnapshotOptions(1, 2), s, nil, log.NewNopLogger())
		require.NoError(t, m.RegisterExtensions(wasmkeeper.NewWasmSnapshotter(s, &a.WasmKeeper)))
		return m
	}
	serving := manager(from, source)
	// The header after the import height still has the IAVL hash, so the first
	// height a joining node can check is the next one.
	refuseImported := func() {
		_, err := serving.Create(uint64(imported))
		require.ErrorContains(t, err, "were committed on IAVL")
		list, err := serving.List()
		require.NoError(t, err)
		require.Empty(t, list)
	}
	refuseImported()
	want := commitBlock(from, source)
	refuseImported()
	snap, err := serving.Create(uint64(want.Version))
	require.NoError(t, err)

	target, _ := testapp.NewNibiruTestApp(app.GenesisState{})
	targetDB := openPebble(t)
	to := flatFor(t, target, targetDB.DB())
	joining := manager(to, target)
	require.NoError(t, joining.RestoreWithAppHash(*snap, want.Hash))
	// Supply the same trusted header as the embedded state sync reactor.
	stamp := time.Unix(want.Version, 0).UTC()
	to.SetSnapshotHeader(want.Version, want.Hash, stamp)
	for i := range snap.Chunks {
		chunk, err := serving.LoadChunk(snap.Height, snap.Format, i)
		require.NoError(t, err)
		_, err = joining.RestoreChunk(chunk)
		require.NoError(t, err)
	}
	require.Equal(t, want, to.LastCommitID())

	// The new node's own VM serves every code in the restored state.
	ctx = sdk.NewContext(to.CacheMultiStore(), tmproto.Header{Height: want.Version}, false, log.NewNopLogger())
	found := 0
	target.WasmKeeper.IterateCodeInfos(ctx, func(id uint64, _ wasmtypes.CodeInfo) bool {
		found++
		code, err := target.WasmKeeper.GetByteCode(ctx, id)
		require.NoError(t, err)
		require.NotEmpty(t, code)
		if original, ok := added[id]; ok {
			require.Equal(t, original, code)
			delete(added, id)
		}
		return false
	})
	require.Empty(t, added, "found %d codes", found)

	// After a restart it commits the next block with the same hash.
	require.NoError(t, to.Close())
	to = flatFor(t, target, targetDB.DB())
	restored, err := to.GetCommitInfo(want.Version)
	require.NoError(t, err)
	require.Equal(t, stamp, restored.Timestamp)
	require.Equal(t, want, to.LastCommitID())
	require.Equal(t, commitBlock(from, source), commitBlock(to, target))
}
