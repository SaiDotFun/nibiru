//go:build pebbledb

package router_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func openPebble(t *testing.T, dir, name string, readOnly bool) *dbm.PebbleDB {
	t.Helper()
	db, err := dbm.NewPebbleDBWithOpts(name, dir, &pebble.Options{ReadOnly: readOnly})
	require.NoError(t, err)
	return db
}

// switchNode runs IAVL to height last in dir. The copy is imported at height
// imported, follows to last, and is handed over. prune are heights that IAVL drops.
func switchNode(t *testing.T, dir string, imported int64, prune ...int64) {
	t.Helper()
	iavlDB := openPebble(t, dir, "application", false)
	iavl := openApp(t, iavlDB, false)
	for range last {
		block(iavl)
	}
	flatDB := openPebble(t, dir, "flat", false)
	_, err := live.Import(context.Background(), iavlDB, flatDB, live.Options{Height: imported})
	require.NoError(t, err)
	_, err = multi.Adopt(flatDB.DB(), imported, time.Unix(1000*imported, 0).UTC())
	require.NoError(t, err)
	if imported < last {
		store := multi.NewStore(flatDB.DB(), log.NewNopLogger())
		following := openApp(t, flatDB, false, func(app *baseapp.BaseApp) { app.SetCMS(store) })
		for following.LastBlockHeight() < last {
			block(following)
		}
		require.NoError(t, store.Close())
		info, err := iavl.CommitMultiStore().GetCommitInfo(last)
		require.NoError(t, err)
		require.NoError(t, multi.HandOff(flatDB.DB(), info))
	}
	if len(prune) > 0 {
		require.NoError(t, iavl.CommitMultiStore().(types.HeightPruner).PruneStores(false, prune))
	}
	require.NoError(t, flatDB.Close())
	require.NoError(t, iavlDB.Close())
}

type switched struct {
	app            *baseapp.BaseApp
	routed         *router.Store
	flatDB, frozen *dbm.PebbleDB
}

func openSwitched(t *testing.T, dir string) switched {
	t.Helper()
	flatDB, frozen := openPebble(t, dir, "flat", false), openPebble(t, dir, "application", true)
	routed, err := router.NewStore(multi.NewStore(flatDB.DB(), log.NewNopLogger()), flatDB.DB(), frozen, log.NewNopLogger())
	require.NoError(t, err)
	app := openApp(t, flatDB, true, func(app *baseapp.BaseApp) { app.SetCMS(routed) })
	return switched{app, routed, flatDB, frozen}
}

func (s switched) close(t *testing.T) {
	t.Helper()
	require.NoError(t, s.routed.Close())
	require.NoError(t, s.flatDB.Close())
	require.NoError(t, s.frozen.Close(), "an open iterator or snapshot is an error here")
}

// oracle returns the records at every height from a node that stays on IAVL.
func oracle(t *testing.T, to int64) (want [][]string) {
	t.Helper()
	app := openApp(t, dbm.NewMemDB(), true)
	want = [][]string{nil}
	for h := int64(1); h <= to; h++ {
		block(app)
		ctx, err := app.CreateQueryContext(h, false)
		require.NoError(t, err)
		want = append(want, dump(ctx, bankKey, wasmKey))
	}
	return want
}

// requireHeight checks the records, the block time and /store/bank/key.
func requireHeight(t *testing.T, app *baseapp.BaseApp, h int64, want []string) {
	t.Helper()
	ctx, err := app.CreateQueryContext(h, false)
	require.NoError(t, err, "height %d", h)
	require.Equal(t, want, dump(ctx, bankKey, wasmKey), "height %d", h)
	if h != app.LastBlockHeight() {
		require.Equal(t, time.Unix(1000*h, 0).UTC(), ctx.BlockTime(), "height %d", h)
	}
	for i := range byte(20) {
		key := []byte{1, i}
		res := app.Query(abci.RequestQuery{Path: "/store/bank/key", Data: key, Height: h})
		require.Zero(t, res.Code, res.Log)
		require.Equal(t, ctx.KVStore(bankKey).Get(key), res.Value, "height %d, key %X", h, key)
	}
}

// Both ways to switch: an import of the stopped store, and a copy that followed.
func TestReviewHeightsAroundTheSwitch(t *testing.T) {
	want := oracle(t, last+2)
	for _, imported := range []int64{last, 6} {
		t.Run(fmt.Sprintf("imported=%d", imported), func(t *testing.T) {
			dir := t.TempDir()
			switchNode(t, dir, imported)
			n := openSwitched(t, dir)
			for n.app.LastBlockHeight() < last+2 {
				for h := int64(1); h <= n.app.LastBlockHeight(); h++ {
					requireHeight(t, n.app, h, want[h])
				}
				block(n.app)
			}
			var held []sdk.Context // never released, as a slow client would do
			for h := int64(1); h <= last+2; h++ {
				requireHeight(t, n.app, h, want[h])
				ctx, err := n.app.CreateQueryContext(h, false)
				require.NoError(t, err)
				held = append(held, ctx)
			}
			n.close(t)
			require.Len(t, held, last+2)
		})
	}
}

// A height that IAVL pruned must not look like a missing key.
func TestReviewPrunedIAVLHeight(t *testing.T) {
	dir := t.TempDir()
	switchNode(t, dir, last, 4)
	n := openSwitched(t, dir)
	defer n.close(t)
	_, err := n.app.CreateQueryContext(4, false)
	require.ErrorContains(t, err, "pruned", "gRPC and JSON-RPC")
	res := n.app.Query(abci.RequestQuery{Path: "/store/bank/key", Data: []byte{1, 1}, Height: 4})
	require.NotZero(t, res.Code, "store query: value %X, log %q", res.Value, res.Log)
}

// IAVL can prove every height up to last, also those that flat covers.
func TestReviewProofsUpToTheSwitch(t *testing.T) {
	for _, imported := range []int64{last, 6} {
		t.Run(fmt.Sprintf("imported=%d", imported), func(t *testing.T) {
			dir := t.TempDir()
			switchNode(t, dir, imported)
			n := openSwitched(t, dir)
			defer n.close(t)
			block(n.app)
			for h := int64(2); h <= last; h++ {
				res := n.app.Query(abci.RequestQuery{Path: "/store/bank/key", Data: []byte{1, 1}, Height: h, Prove: true})
				require.Zero(t, res.Code, "height %d: %s", h, res.Log)
				require.NotEmpty(t, res.ProofOps.Ops)
			}
		})
	}
}

// A store that an upgrade added while the node ran on IAVL is empty
// below that height, as it is for one added after the switch.
func TestReviewStoreAddedBeforeTheSwitch(t *testing.T) {
	midKey := types.NewKVStoreKey("mid")
	open := func(db dbm.DB, options ...func(*baseapp.BaseApp)) *baseapp.BaseApp {
		app := baseapp.NewBaseApp("router", log.NewNopLogger(), db, nil, options...)
		app.MountStores(bankKey, wasmKey, memKey, midKey)
		app.SetStoreLoader(func(ms sdk.CommitMultiStore) error {
			if ms.LastCommitID().Version == 5 {
				return ms.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Added: []string{"mid"}})
			}
			return ms.LoadLatestVersion()
		})
		return app
	}
	dir := t.TempDir()
	iavlDB := openPebble(t, dir, "application", false)
	old := openApp(t, iavlDB, false)
	for range 5 {
		block(old)
	}
	iavl := open(iavlDB)
	// The loader sees version 0 before loading, so name the upgrade directly.
	iavl.SetStoreLoader(func(ms sdk.CommitMultiStore) error {
		return ms.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Added: []string{"mid"}})
	})
	require.NoError(t, iavl.LoadLatestVersion())
	for iavl.LastBlockHeight() < last {
		block(iavl)
	}
	flatDB := openPebble(t, dir, "flat", false)
	defer flatDB.Close()
	_, err := live.Import(context.Background(), iavlDB, flatDB, live.Options{})
	require.NoError(t, err)
	_, err = multi.Adopt(flatDB.DB(), last, time.Unix(1000*last, 0).UTC())
	require.NoError(t, err)
	require.NoError(t, iavlDB.Close())
	frozen := openPebble(t, dir, "application", true)
	defer frozen.Close()
	store := multi.NewStore(flatDB.DB(), log.NewNopLogger())
	defer store.Close()
	routed, err := router.NewStore(store, flatDB.DB(), frozen, log.NewNopLogger())
	require.NoError(t, err)
	app := open(flatDB, func(app *baseapp.BaseApp) { app.SetCMS(routed) })
	require.NoError(t, app.LoadLatestVersion())
	ctx, err := app.CreateQueryContext(3, false)
	require.NoError(t, err)
	require.NotEmpty(t, dump(ctx, bankKey))
	require.NotPanics(t, func() { require.Empty(t, dump(ctx, midKey)) })
	res := app.Query(abci.RequestQuery{Path: "/store/mid/key", Data: []byte{1}, Height: 3})
	require.Zero(t, res.Code, res.Log)
	require.Empty(t, res.Value)
}

// A damaged coverage record is not a height in the future.
func TestReviewDamagedCoverage(t *testing.T) {
	dir := t.TempDir()
	switchNode(t, dir, last)
	n := openSwitched(t, dir)
	defer n.close(t)
	require.NoError(t, n.flatDB.SetSync(flat.MetaKey("prune/cutoff"), []byte("bad")))
	_, err := n.routed.CacheMultiStoreWithVersion(last)
	require.ErrorIs(t, err, flat.ErrCorrupt)
}

// A process with both stores open is killed while it commits and reads.
func TestReviewKill(t *testing.T) {
	if dir := os.Getenv("ROUTER_KILL_DIR"); dir != "" {
		n := openSwitched(t, dir)
		go func() {
			for h := int64(1); ; h = h%last + 1 {
				ms, err := n.routed.CacheMultiStoreWithVersion(h)
				if err != nil {
					panic(err)
				}
				ms.GetKVStore(bankKey).Get([]byte{1, 1})
			}
		}()
		for {
			block(n.app)
		}
	}
	dir := t.TempDir()
	switchNode(t, dir, 6)
	tip := int64(last)
	for i := range 6 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReviewKill$")
		cmd.Env = append(os.Environ(), "ROUTER_KILL_DIR="+dir)
		require.NoError(t, cmd.Start())
		time.Sleep(time.Duration(300+150*i) * time.Millisecond)
		require.NoError(t, cmd.Process.Kill())
		require.ErrorContains(t, cmd.Wait(), "killed", "the child must not end by itself")

		n := openSwitched(t, dir)
		reached := n.app.LastBlockHeight()
		t.Logf("kill %d: height %d, was %d", i, reached, tip)
		require.GreaterOrEqual(t, reached, tip)
		want := oracle(t, reached)
		for _, h := range []int64{1, 5, 6, last - 1, last, last + 1, reached - 1, reached} {
			if h <= reached {
				requireHeight(t, n.app, h, want[h])
			}
		}
		n.close(t)
		tip = reached
	}
	require.Greater(t, tip, int64(last), "no child committed a block")
}
