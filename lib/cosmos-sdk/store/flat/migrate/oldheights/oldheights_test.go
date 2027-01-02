//go:build pebbledb

package oldheights_test

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/oldheights"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var keys = []types.StoreKey{types.NewKVStoreKey("bank"), types.NewKVStoreKey("wasm")}

type store interface {
	types.CommitMultiStore
	SetCommitHeader(tmproto.Header)
}

func load(t *testing.T, s store, opts pruningtypes.PruningOptions) {
	t.Helper()
	s.SetPruning(opts)
	for _, key := range keys {
		s.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	}
	require.NoError(t, s.LoadLatestVersion())
}

func commit(t *testing.T, s store) {
	t.Helper()
	h := s.LastCommitID().Version + 1
	rng := rand.New(rand.NewSource(h))
	for _, key := range keys {
		for range 6 {
			k, kv := []byte{1, byte(rng.Intn(16))}, s.GetKVStore(key)
			if rng.Intn(4) == 0 {
				kv.Delete(k)
			} else {
				kv.Set(k, []byte{byte(h), byte(rng.Int())})
			}
		}
	}
	s.SetCommitHeader(tmproto.Header{Height: h, Time: time.Unix(h, 0).UTC()})
	require.Equal(t, h, s.Commit().Version)
}

func switchedDB(t *testing.T, tip int64) (*pebble.DB, dbm.DB) {
	t.Helper()
	ctx := t.Context()
	logger := log.NewNopLogger()
	opts := pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)
	old := dbm.NewMemDB()
	t.Cleanup(func() { old.Close() })
	iavl := rootmulti.NewStore(old, logger)
	load(t, iavl, opts)
	for range 5 {
		commit(t, iavl)
	}
	dst, err := dbm.NewPebbleDBWithOpts("flat", "", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	t.Cleanup(func() { dst.Close() })
	db := dst.DB()
	_, err = live.Import(ctx, old, dst, live.Options{Height: 5})
	require.NoError(t, err)
	_, err = multi.Adopt(db, 5, time.Unix(5, 0).UTC())
	require.NoError(t, err)
	node := multi.NewStore(db, logger)
	load(t, node, opts)
	for h := int64(6); h <= tip; h++ {
		commit(t, node)
	}
	require.NoError(t, node.Close())
	return db, old
}

func TestPrunedBoundary(t *testing.T) {
	for _, tip := range []int64{7, 8} {
		t.Run(fmt.Sprintf("tip%d", tip), func(t *testing.T) {
			db, old := switchedDB(t, tip)
			p, err := prune.New(db, pruningtypes.NewCustomPruningOptions(1, 10), 0)
			require.NoError(t, err)
			defer p.Close()
			_, err = p.Prune(t.Context(), tip)
			require.NoError(t, err)
			r, err := oldheights.Check(t.Context(), db, old)
			require.NoError(t, err)
			require.Equal(t, tip-1, r.Published)
			require.Equal(t, r.Published, r.Verified, "%+v", r)
			require.Empty(t, r.NeedsIAVL)

			restore := omitStore(t, db, r.Published, "wasm")
			defer restore()
			r, err = oldheights.Check(t.Context(), db, old)
			require.NoError(t, err)
			require.Equal(t, tip, r.Verified)
			require.Contains(t, r.Blockers, fmt.Sprintf("height %d: wasm: unlisted store has records", tip-1))
		})
	}
}

func TestInteriorGap(t *testing.T) {
	ctx := t.Context()
	db, old := switchedDB(t, 7)
	audit := func() oldheights.Report {
		r, err := oldheights.Check(ctx, db, old)
		require.NoError(t, err)
		require.NotEmpty(t, r.Blockers)
		return r
	}
	require.Equal(t, []int64{1, 4}, audit().NeedsIAVL)
	require.NoError(t, backfill.Run(ctx, backfill.Config{Source: old, Dest: db, Workers: 1}))
	r := audit()
	require.EqualValues(t, 1, r.Verified, "%+v", r)
	require.Empty(t, r.NeedsIAVL)
	omitWasm := func(h int64) oldheights.Report {
		restore := omitStore(t, db, h, "wasm")
		defer restore()
		return audit()
	}
	r = omitWasm(6)
	require.EqualValues(t, 7, r.Verified, "%+v", r)
	require.Contains(t, r.Blockers, "height 6: wasm: unlisted store has records")
	require.Equal(t, []int64{1, 5}, r.NeedsIAVL)
	require.Zero(t, omitWasm(7).Verified)
	require.NoError(t, db.Delete(history.CommitInfoKey(3), pebble.Sync))
	r = audit()
	require.EqualValues(t, 1, r.Published)
	require.EqualValues(t, 4, r.Verified)
	require.Equal(t, []int64{1, 3}, r.NeedsIAVL)
}

func omitStore(t *testing.T, db *pebble.DB, h int64, name string) func() {
	t.Helper()
	key := history.CommitInfoKey(h)
	raw, c, err := db.Get(key)
	require.NoError(t, err)
	original := append([]byte(nil), raw...)
	require.NoError(t, c.Close())
	var info types.CommitInfo
	require.NoError(t, info.Unmarshal(original))
	before := len(info.StoreInfos)
	info.StoreInfos = slices.DeleteFunc(info.StoreInfos, func(s types.StoreInfo) bool { return s.Name == name })
	require.Len(t, info.StoreInfos, before-1)
	broken, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, db.Set(key, broken, pebble.Sync))
	return func() {
		require.NoError(t, db.Set(key, original, pebble.Sync))
	}
}

func TestStoreLayoutAtEachHeight(t *testing.T) {
	ctx := t.Context()
	logger := log.NewNopLogger()
	old := dbm.NewMemDB()
	defer old.Close()
	bank, retired, gone := types.NewKVStoreKey("bank"), types.NewKVStoreKey("devgas"), types.NewKVStoreKey("authz")
	mount := func(s store, keys ...types.StoreKey) {
		s.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
		for _, key := range keys {
			s.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
		}
	}
	source := rootmulti.NewStore(old, logger)
	mount(source, bank, retired, gone)
	require.NoError(t, source.LoadLatestVersion())
	key := []byte("key")
	for _, k := range []types.StoreKey{bank, retired, gone} {
		source.GetKVStore(k).Set(key, []byte(k.Name()))
	}
	source.Commit()
	source = rootmulti.NewStore(old, logger)
	mount(source, bank, retired, gone)
	require.NoError(t, source.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Deleted: []string{retired.Name()}}))
	source.Commit()
	source.Commit()
	dst, err := dbm.NewPebbleDBWithOpts("flat", "", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	defer dst.Close()
	db := dst.DB()
	res, err := live.Import(ctx, old, dst, live.Options{})
	require.NoError(t, err)
	_, err = multi.Adopt(db, res.Height, res.Timestamp)
	require.NoError(t, err)
	first := types.NewKVStoreKey("first")
	node := multi.NewStore(db, logger)
	mount(node, bank, gone, first)
	require.NoError(t, node.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Deleted: []string{gone.Name()}, Added: []string{first.Name()}}))
	node.GetKVStore(first).Set(key, []byte("first"))
	node.Commit()
	require.NoError(t, node.Close())
	added := types.NewKVStoreKey("new")
	node = multi.NewStore(db, logger)
	mount(node, bank, first, added)
	require.NoError(t, node.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Added: []string{added.Name()}}))
	node.GetKVStore(added).Set(key, []byte("added"))
	node.Commit()
	node.Commit()
	require.NoError(t, node.Close())
	node = multi.NewStore(db, logger)
	mount(node, bank, first, added)
	require.NoError(t, node.LoadLatestVersionAndUpgrade(&types.StoreUpgrades{Deleted: []string{added.Name()}}))
	node.Commit()
	require.NoError(t, node.Close())
	require.NoError(t, backfill.Run(ctx, backfill.Config{Source: old, Dest: db, Workers: 1, VerifyBeforePublish: true}))
	report, err := oldheights.Check(ctx, db, old)
	require.NoError(t, err)
	require.EqualValues(t, 1, report.Verified, "%+v", report)
	require.Empty(t, report.NeedsIAVL)

	t.Run("omitted throughout lifetime", func(t *testing.T) {
		restore5 := omitStore(t, db, 5, added.Name())
		defer restore5()
		restore6 := omitStore(t, db, 6, added.Name())
		defer restore6()
		r, err := oldheights.Check(ctx, db, old)
		require.NoError(t, err)
		require.EqualValues(t, 7, r.Verified, "%+v", r)
		require.Contains(t, r.Blockers, "height 6: new: unlisted store has records")
	})

	t.Run("future store visible at import", func(t *testing.T) {
		k := flat.HistoryKey(first.Name(), key, 4)
		raw, c, err := db.Get(k)
		require.NoError(t, err)
		original := append([]byte(nil), raw...)
		require.NoError(t, c.Close())
		require.NoError(t, db.Delete(k, pebble.Sync))
		defer func() { require.NoError(t, db.Set(k, original, pebble.Sync)) }()
		r, err := oldheights.Check(ctx, db, old)
		require.NoError(t, err)
		require.EqualValues(t, 4, r.Verified, "%+v", r)
		require.Equal(t, []int64{1, 3}, r.NeedsIAVL)
		require.Contains(t, r.Blockers, "height 3: first: unlisted store has records")
	})

	t.Run("future store visible before import", func(t *testing.T) {
		k := flat.HistoryKey(first.Name(), key, 3)
		require.NoError(t, db.Set(k, flat.EncodeValue(flat.Value{Present: true, Bytes: []byte("leaked")}), pebble.Sync))
		defer func() { require.NoError(t, db.Delete(k, pebble.Sync)) }()
		r, err := oldheights.Check(ctx, db, old)
		require.NoError(t, err)
		require.EqualValues(t, 3, r.Verified, "%+v", r)
		require.Equal(t, []int64{1, 2}, r.NeedsIAVL)
		require.Contains(t, r.Blockers, "height 2: first: unlisted store has records")
	})

	require.NoError(t, db.Set(flat.HistoryKey(retired.Name(), key, 2), flat.EncodeValue(flat.Value{Present: true, Bytes: []byte("changed")}), pebble.Sync))
	report, err = oldheights.Check(ctx, db, old)
	require.NoError(t, err)
	require.EqualValues(t, 2, report.Verified, "%+v", report)
	require.Contains(t, report.Blockers, "height 1: devgas: ordered values differ")
}
