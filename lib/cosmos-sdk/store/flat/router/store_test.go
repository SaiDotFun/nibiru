//go:build pebbledb

package router_test

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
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
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

const last, tip = 10, 16 // the last IAVL block and the tip

var (
	bankKey = types.NewKVStoreKey("bank")
	wasmKey = types.NewKVStoreKey("wasm")
	memKey  = types.NewMemoryStoreKey("mem")
	newKey  = types.NewKVStoreKey("new") // added at last+1
)

func openApp(t *testing.T, db dbm.DB, withNew bool, options ...func(*baseapp.BaseApp)) *baseapp.BaseApp {
	t.Helper()
	app := baseapp.NewBaseApp("router", log.NewNopLogger(), db, nil, options...)
	app.MountStores(bankKey, wasmKey, memKey)
	if withNew {
		app.MountStores(newKey)
		app.SetStoreLoader(func(ms sdk.CommitMultiStore) error {
			if ms.LastCommitID().Version == last {
				return ms.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Added: []string{"new"}})
			}
			return ms.LoadLatestVersion()
		})
	}
	require.NoError(t, app.LoadLatestVersion())
	return app
}

func block(app *baseapp.BaseApp) {
	h := app.LastBlockHeight() + 1
	header := tmproto.Header{Height: h, Time: time.Unix(1000*h, 0).UTC()}
	app.BeginBlock(sdk.RequestBeginBlock{Header: header})
	ctx := app.NewContext(false, header)
	rng := rand.New(rand.NewSource(h))
	for _, key := range []types.StoreKey{bankKey, wasmKey} {
		for range 15 {
			k := []byte{1, byte(rng.Intn(20))}
			switch rng.Intn(4) {
			case 0:
				ctx.KVStore(key).Delete(k)
			case 1:
				ctx.KVStore(key).Set(k, []byte{})
			default:
				ctx.KVStore(key).Set(k, []byte{byte(h), byte(rng.Int())})
			}
		}
	}
	if h > last {
		ctx.KVStore(newKey).Set([]byte("height"), []byte{byte(h)})
	}
	app.Commit()
}

func dump(ctx sdk.Context, keys ...types.StoreKey) (out []string) {
	for _, key := range keys {
		it := ctx.KVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, fmt.Sprintf("%s/%X=%X", key.Name(), it.Key(), it.Value()))
		}
		it.Close()
	}
	return out
}

// TestAppReadsAcrossTheSwitch asks a BaseApp that switched after block 10 for
// every height, and compares it with an app that stayed on IAVL.
func TestAppReadsAcrossTheSwitch(t *testing.T) {
	// Without the fast index in the old database, IAVL would build it on load.
	for _, fastIndex := range []bool{true, false} {
		t.Run(fmt.Sprintf("fastIndex=%v", fastIndex), func(t *testing.T) { testReads(t, fastIndex) })
	}
}

func testReads(t *testing.T, fastIndex bool) {
	dir := t.TempDir()
	open := func(name string, readOnly bool) *dbm.PebbleDB {
		db, err := dbm.NewPebbleDBWithOpts(name, dir, &pebble.Options{ReadOnly: readOnly})
		require.NoError(t, err)
		return db
	}
	reference := openApp(t, dbm.NewMemDB(), false)
	iavlDB := open("application", false)
	iavl := openApp(t, iavlDB, false, baseapp.SetIAVLDisableFastNode(!fastIndex))
	for range last {
		block(reference)
		block(iavl)
	}

	flatDB := open("flat", false)
	defer flatDB.Close()
	_, err := live.Import(context.Background(), iavlDB, flatDB, live.Options{Height: last})
	require.NoError(t, err)
	_, err = multi.Adopt(flatDB.DB(), last, time.Unix(1000*last, 0).UTC())
	require.NoError(t, err)
	require.NoError(t, iavlDB.Close())
	frozenDB := open("application", true) // a write to it is an error
	defer frozenDB.Close()

	flatStore := multi.NewStore(flatDB.DB(), log.NewNopLogger())
	defer flatStore.Close()
	routed, err := router.NewStore(flatStore, flatDB.DB(), frozenDB, log.NewNopLogger())
	require.NoError(t, err)
	app := openApp(t, flatDB, true, func(app *baseapp.BaseApp) { app.SetCMS(routed) })
	require.Equal(t, iavl.LastCommitID(), app.LastCommitID())
	var want [tip + 1][]string
	for h := int64(1); h <= last; h++ {
		ctx, err := reference.CreateQueryContext(h, false)
		require.NoError(t, err)
		want[h] = dump(ctx, bankKey, wasmKey)
	}

	check := func(h int64) {
		ctx, err := app.CreateQueryContext(h, false)
		require.NoError(t, err, "height %d", h)
		got := dump(ctx, bankKey, wasmKey)
		if h <= last {
			require.Equal(t, want[h], got, "height %d", h)
			require.Empty(t, dump(ctx, newKey), "height %d is before the store existed", h)
		} else {
			require.Equal(t, []string{fmt.Sprintf("new/%X=%02X", "height", h)}, dump(ctx, newKey))
		}
		require.Empty(t, dump(ctx, memKey))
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

	var readers sync.WaitGroup
	stop := make(chan struct{})
	for range 3 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for h := int64(1); ; h = h%last + 1 {
				select {
				case <-stop:
					return
				default:
				}
				// Not through BaseApp, which reads its check state without a lock.
				ms, err := routed.CacheMultiStoreWithVersion(h)
				if err != nil {
					t.Errorf("height %d while blocks run: %v", h, err)
					return
				}
				ctx := sdk.NewContext(ms, tmproto.Header{}, true, log.NewNopLogger())
				if fmt.Sprint(dump(ctx, bankKey, wasmKey)) != fmt.Sprint(want[h]) {
					t.Errorf("height %d while blocks run: wrong records", h)
					return
				}
			}
		}()
	}
	for app.LastBlockHeight() < tip {
		block(app)
	}
	close(stop)
	readers.Wait()
	for h := int64(1); h <= tip; h++ {
		check(h)
	}
	_, err = app.CreateQueryContext(tip+1, false)
	require.Error(t, err)

	proof := app.Query(abci.RequestQuery{Path: "/store/bank/key", Data: []byte{1, 1}, Height: 5, Prove: true})
	require.Zero(t, proof.Code, proof.Log)
	require.NotEmpty(t, proof.ProofOps.Ops, "IAVL heights keep their proofs")

	// Hold the old view across publication, then read the same height on flat.
	old, err := app.CreateQueryContext(5, false)
	require.NoError(t, err)
	require.NoError(t, backfill.Run(t.Context(), backfill.Config{Source: frozenDB, Dest: flatDB.DB()}))
	current, err := app.CreateQueryContext(5, false)
	require.NoError(t, err)
	require.Equal(t, old.BlockTime(), current.BlockTime())
	require.Equal(t, want[5], dump(old, bankKey, wasmKey))
	require.Equal(t, want[5], dump(current, bankKey, wasmKey))
	var missing, empty bool
	for _, key := range []types.StoreKey{bankKey, wasmKey} {
		for i := range byte(20) {
			k := []byte{1, i}
			value := old.KVStore(key).Get(k)
			require.Equal(t, value, current.KVStore(key).Get(k))
			missing = missing || value == nil
			empty = empty || (value != nil && len(value) == 0)
		}
	}
	require.True(t, missing && empty, "exercise absent and present-empty values")
	require.Positive(t, old.GasMeter().GasConsumed())
	require.Equal(t, old.GasMeter().GasConsumed(), current.GasMeter().GasConsumed())
	for h := int64(1); h <= last; h++ {
		check(h)
	}
	proof = app.Query(abci.RequestQuery{Path: "/store/bank/key", Data: []byte{1, 1}, Height: 5, Prove: true})
	require.Zero(t, proof.Code, proof.Log)
	require.NotEmpty(t, proof.ProofOps.Ops)

	// Pruning prevents new reads on either engine. Open views stay valid.
	require.NoError(t, flatDB.SetSync(flat.MetaKey("prune/cutoff"), sdk.Uint64ToBigEndian(last+2)))
	_, err = routed.CacheMultiStoreWithVersion(last + 1)
	require.ErrorIs(t, err, flat.ErrPruned)
	res := app.Query(abci.RequestQuery{Path: "/store/bank/key", Data: []byte{1, 1}, Height: last + 1})
	require.NotZero(t, res.Code)
	require.Contains(t, res.Log, flat.ErrPruned.Error())
	check(last + 2)

	// A missing height at the cutoff is a gap, unlike the expired height below it.
	require.NoError(t, flatDB.SetSync(backfill.OldestKey(), sdk.Uint64ToBigEndian(last+3)))
	_, err = routed.CacheMultiStoreWithVersion(last + 2)
	require.ErrorIs(t, err, router.ErrGap)
	_, err = routed.CacheMultiStoreWithVersion(last)
	require.ErrorIs(t, err, flat.ErrPruned)
	_, err = app.CreateQueryContext(5, false)
	require.Error(t, err)
	require.Equal(t, want[5], dump(old, bankKey, wasmKey))
	require.Equal(t, want[5], dump(current, bankKey, wasmKey))
}

// Another node's database, or this node's own after it ran on, is refused.
func TestNewStoreRefusesAnotherSource(t *testing.T) {
	db := dbm.NewMemDB()
	app := openApp(t, db, false)
	for range last {
		block(app)
	}
	flatDB, err := dbm.NewPebbleDBWithOpts("flat", t.TempDir(), &pebble.Options{})
	require.NoError(t, err)
	defer flatDB.Close()
	store := multi.NewStore(flatDB.DB(), log.NewNopLogger())
	defer store.Close()
	try := func() error {
		_, err := router.NewStore(store, flatDB.DB(), db, log.NewNopLogger())
		return err
	}
	require.ErrorContains(t, try(), "did not take over")
	_, err = live.Import(context.Background(), db, flatDB, live.Options{Height: last - 1})
	require.NoError(t, err)
	require.ErrorContains(t, try(), "took over at 9")
}
