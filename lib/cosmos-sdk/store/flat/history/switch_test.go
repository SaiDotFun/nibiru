//go:build pebbledb

package history_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

var switchKeys = map[string]*types.KVStoreKey{
	"acc":  types.NewKVStoreKey("acc"),
	"bank": types.NewKVStoreKey("bank"),
	"evm":  types.NewKVStoreKey("evm"),
}

func switchTime(height int64) time.Time { return time.Unix(1_700_000_000+height, 0).UTC() }

// node is a BaseApp whose blocks write the same records on any store.
type node struct {
	t      *testing.T
	app    *baseapp.BaseApp
	server abci.Application
}

func openNode(t *testing.T, store types.CommitMultiStore) *node {
	t.Helper()
	app := baseapp.NewBaseApp("switch", log.NewNopLogger(), dbm.NewMemDB(), nil,
		func(app *baseapp.BaseApp) { app.SetCMS(store) })
	app.MountKVStores(switchKeys)
	app.SetInitChainer(func(sdk.Context, abci.RequestInitChain) abci.ResponseInitChain {
		return abci.ResponseInitChain{}
	})
	app.SetBeginBlocker(func(ctx sdk.Context, _ sdk.RequestBeginBlock) sdk.ResponseBeginBlock {
		rng := rand.New(rand.NewSource(ctx.BlockHeight()))
		for _, name := range []string{"acc", "bank", "evm"} {
			kv := ctx.KVStore(switchKeys[name])
			for range rng.Intn(8) {
				key := []byte{"\x00\x01a\xff"[rng.Intn(4)], "\x00\x01b\xff"[rng.Intn(4)]}
				if rng.Intn(3) == 0 {
					kv.Delete(key)
				} else {
					kv.Set(key, make([]byte, rng.Intn(4)))
				}
			}
		}
		return sdk.ResponseBeginBlock{}
	})
	require.NoError(t, app.LoadLatestVersion())
	return &node{t: t, app: app, server: app.ABCIServer()}
}

func (n *node) runTo(height int64) {
	n.t.Helper()
	ctx := context.Background()
	for h := n.app.LastBlockHeight() + 1; h <= height; h++ {
		if h == 1 {
			_, err := n.server.InitChain(ctx, &abci.RequestInitChain{InitialHeight: 1, Time: switchTime(0)})
			require.NoError(n.t, err)
		}
		_, err := n.server.FinalizeBlock(ctx, &abci.RequestFinalizeBlock{Height: h, Time: switchTime(h)})
		require.NoError(n.t, err)
		_, err = n.server.Commit(ctx, &abci.RequestCommit{})
		require.NoError(n.t, err)
	}
}

func (n *node) blockTime(height int64) time.Time {
	n.t.Helper()
	ctx, err := n.app.CreateQueryContext(height, false)
	require.NoError(n.t, err, "height %d", height)
	return ctx.BlockTime().UTC()
}

// records lists every store at height in both directions.
func (n *node) records(height int64) []string {
	n.t.Helper()
	ctx, err := n.app.CreateQueryContext(height, false)
	require.NoError(n.t, err, "height %d", height)
	var out []string
	for _, name := range []string{"acc", "bank", "evm"} {
		kv := ctx.KVStore(switchKeys[name])
		for _, it := range []types.Iterator{kv.Iterator(nil, nil), kv.ReverseIterator(nil, nil)} {
			for ; it.Valid(); it.Next() {
				require.Equal(n.t, it.Value(), kv.Get(it.Key()))
				out = append(out, fmt.Sprintf("%s/%x=%x", name, it.Key(), it.Value()))
			}
			require.NoError(n.t, it.Close())
		}
	}
	return out
}

// query reads one key by ABCI path. The IAVL store ignores the height of a
// /subspace query, so that path cannot be compared.
func (n *node) query(key string, height int64) *abci.ResponseQuery {
	n.t.Helper()
	res, err := n.server.Query(context.Background(), &abci.RequestQuery{
		Path: "/store/bank/key", Data: []byte(key), Height: height,
	})
	require.NoError(n.t, err)
	return res
}

// requireServed compares every height of n in [oldest, latest] with a chain that
// stayed on IAVL, and requires a clear error outside that range.
func requireServed(t *testing.T, iavl, n *node, oldest, latest int64) {
	t.Helper()
	for h := oldest; h <= latest; h++ {
		require.Equal(t, iavl.records(h), n.records(h), "height %d", h)
		if h < latest {
			require.Equal(t, switchTime(h), n.blockTime(h))
		}
		for _, key := range []string{"a\x00", "ab", "a\xff"} {
			want, got := iavl.query(key, h), n.query(key, h)
			require.Zero(t, got.Code, got.Log)
			require.Equal(t, want.Value, got.Value, "%x at height %d", key, h)
		}
	}
	for _, h := range []int64{1, oldest - 1} {
		if h >= oldest || h < 1 {
			continue
		}
		message := fmt.Sprintf(
			"height is outside retained history: height %d, oldest %d", h, oldest)
		_, err := n.app.CreateQueryContext(h, false)
		require.ErrorContains(t, err, message)
		res := n.query("ab", h)
		require.NotZero(t, res.Code)
		require.Contains(t, res.Log, message)
		require.Empty(t, res.Value)
	}
	_, err := n.app.CreateQueryContext(latest+1, false)
	require.Error(t, err)
}

// TestHistoryAfterSwitch moves a chain from IAVL to the flat store at one
// height and compares every historical read with the same chain left on IAVL.
func TestHistoryAfterSwitch(t *testing.T) {
	const switched, tip = 30, 45
	source, err := dbm.NewPebbleDBWithOpts("iavl", "", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	iavl := openNode(t, rootmulti.NewStore(source, log.NewNopLogger()))
	iavl.runTo(switched)

	target, err := dbm.NewPebbleDBWithOpts("flat", "", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = target.Close() })
	_, err = live.Import(context.Background(), source, target, live.Options{Height: switched})
	require.NoError(t, err)
	_, err = multi.Adopt(target.DB(), switched, switchTime(switched))
	require.NoError(t, err)

	open := func() (*node, *multi.Store) {
		store := multi.NewStore(target.DB(), log.NewNopLogger())
		return openNode(t, store), store
	}
	// Before the first flat block, the node answers like IAVL after a restart.
	// Neither knows the time of the latest block until the next one.
	flat, store := open()
	iavl = openNode(t, rootmulti.NewStore(source, log.NewNopLogger()))
	requireServed(t, iavl, flat, switched, switched)
	require.Equal(t, iavl.blockTime(switched), flat.blockTime(switched))
	require.Equal(t, iavl.app.LastCommitID(), flat.app.LastCommitID())

	iavl.runTo(tip)
	flat.runTo(tip - 5)
	require.Equal(t, switchTime(tip-5), flat.blockTime(tip-5))
	requireServed(t, iavl, flat, switched, tip-5)

	require.NoError(t, store.Close())
	flat, store = open()
	requireServed(t, iavl, flat, switched, tip-5)

	// Backfill runs beside new blocks and opens the older heights.
	done := make(chan error, 1)
	go func() {
		done <- backfill.Run(context.Background(), backfill.Config{Source: source, Dest: target.DB()})
	}()
	flat.runTo(tip)
	require.NoError(t, <-done)
	requireServed(t, iavl, flat, 1, tip)

	// A query without a height gets the latest state from either store. Add
	// blocks until one changes the key, so that the height before differs.
	latest := int64(tip)
	for bytes.Equal(iavl.query("ab", latest-1).Value, iavl.query("ab", latest).Value) {
		latest++
		iavl.runTo(latest)
		flat.runTo(latest)
	}
	for _, n := range []*node{iavl, flat} {
		require.Equal(t, iavl.query("ab", latest).Value, n.query("ab", 0).Value)
	}
	require.NoError(t, store.Close())
}

type sourceFunc func(key []byte) ([]byte, error)

func (f sourceFunc) Get(key []byte) ([]byte, error) { return f(key) }

// TestHistoryAfterPowerLoss cuts the power at each stage of the switch. The
// node must reopen at the last synced height and serve exactly the heights that
// its coverage promises.
func TestHistoryAfterPowerLoss(t *testing.T) {
	const switched, tip = 30, 36
	source, err := dbm.NewPebbleDBWithOpts("iavl", "", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	iavl := openNode(t, rootmulti.NewStore(source, log.NewNopLogger()))
	iavl.runTo(tip)

	disk := vfs.NewStrictMem()
	// Make the database directory itself durable, or a cut removes it.
	require.NoError(t, disk.MkdirAll("/flat.db", 0o755))
	root, err := disk.OpenDir("/")
	require.NoError(t, err)
	require.NoError(t, root.Sync())
	require.NoError(t, root.Close())

	var (
		db    *dbm.PebbleDB
		store *multi.Store
		flat  *node
	)
	openDB := func() {
		t.Helper()
		db, err = dbm.NewPebbleDBWithOpts("flat", "/", &pebble.Options{FS: disk})
		require.NoError(t, err)
	}
	open := func() {
		t.Helper()
		openDB()
		store = multi.NewStore(db.DB(), log.NewNopLogger())
		flat = openNode(t, store)
	}
	// cut loses every write that was not synced before it, and all of unsynced.
	cut := func(unsynced func()) {
		t.Helper()
		disk.SetIgnoreSyncs(true)
		unsynced()
		require.NoError(t, store.Close())
		_ = db.Close()
		disk.ResetToSyncedState()
		disk.SetIgnoreSyncs(false)
		open()
	}
	ctx := context.Background()
	finalize := func(height int64) []byte {
		t.Helper()
		res, err := flat.server.FinalizeBlock(ctx,
			&abci.RequestFinalizeBlock{Height: height, Time: switchTime(height)})
		require.NoError(t, err)
		return res.AppHash
	}
	commit := func() {
		t.Helper()
		_, err := flat.server.Commit(ctx, &abci.RequestCommit{})
		require.NoError(t, err)
	}

	openDB()
	_, err = live.Import(ctx, source, db, live.Options{Height: switched})
	require.NoError(t, err)
	_, err = multi.Adopt(db.DB(), switched, switchTime(switched))
	require.NoError(t, err)
	require.NoError(t, db.Close())
	open()
	cut(func() {})
	requireServed(t, iavl, flat, switched, switched)

	// Consensus compares this with the header of the next block, which was
	// made from the IAVL state.
	imported, err := iavl.app.CommitMultiStore().GetCommitInfo(switched)
	require.NoError(t, err)
	require.Equal(t, imported.CommitID(), flat.app.LastCommitID())

	for height := int64(switched + 1); height <= tip; height++ {
		var finalized, lost []byte
		cut(func() { finalized = finalize(height) })
		requireServed(t, iavl, flat, switched, height-1)
		cut(func() { lost = finalize(height); commit() })
		requireServed(t, iavl, flat, switched, height-1)
		if height == switched+1 {
			require.Equal(t, imported.CommitID(), flat.app.LastCommitID())
		}

		require.Equal(t, finalized, lost)
		require.Equal(t, finalized, finalize(height), "the replayed block has the same hash")
		commit()
		cut(func() {})
		requireServed(t, iavl, flat, switched, height)
		require.Equal(t, finalized, flat.app.LastCommitID().Hash)
	}

	// Cut the backfill after more and more source reads until one run finishes.
	cuts := 0
	for reads := 1; ; reads += 7 {
		runCtx, cancel := context.WithCancel(ctx)
		left := reads
		err := backfill.Run(runCtx, backfill.Config{
			Dest: db.DB(),
			Source: sourceFunc(func(key []byte) ([]byte, error) {
				if left--; left == 0 {
					disk.SetIgnoreSyncs(true)
					cancel()
				}
				return source.Get(key)
			}),
		})
		cancel()
		if err == nil && left > 0 {
			break
		}
		cuts++
		cut(func() {})
		coverage, err := history.ReadCoverage(db.DB())
		require.NoError(t, err)
		require.Equal(t, int64(tip), coverage.Tip)
		requireServed(t, iavl, flat, coverage.Oldest, tip)
	}
	require.Positive(t, cuts)
	cut(func() {})
	requireServed(t, iavl, flat, 1, tip)
	require.NoError(t, store.Close())
	require.NoError(t, db.Close())
}
