//go:build pebbledb

package live

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"golang.org/x/sync/errgroup"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Tests cut stores into small subtrees so that each has several.
const testShard = 50

type state map[string]map[string]string

// chain is an application database written by the real IAVL multistore, with the
// expected records of every height.
type chain struct {
	db     dbm.DB
	store  *rootmulti.Store
	keys   map[string]*storetypes.KVStoreKey
	r      *rand.Rand
	states []state // by height; [0] is empty
	hashes [][]byte
}

func newChain(t *testing.T, db dbm.DB, fast bool) *chain {
	t.Helper()
	c := &chain{
		db:     db,
		store:  rootmulti.NewStore(db, log.NewNopLogger()),
		keys:   map[string]*storetypes.KVStoreKey{},
		r:      rand.New(rand.NewSource(7)),
		states: []state{{"bank": {}, "bank2": {}, "empty": {}, "wasm": {}}},
		hashes: [][]byte{nil},
	}
	c.store.SetIAVLDisableFastNode(!fast)
	for name := range c.states[0] {
		c.keys[name] = storetypes.NewKVStoreKey(name)
		c.store.MountStoreWithDB(c.keys[name], storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, c.store.LoadLatestVersion())
	return c
}

func (c *chain) commit() {
	next := state{}
	for name, records := range c.states[len(c.states)-1] {
		next[name] = map[string]string{}
		for k, v := range records {
			next[name][k] = v
		}
	}
	for name, writes := range map[string]int{"bank": 40, "bank2": 1, "wasm": 200} {
		kv := c.store.GetKVStore(c.keys[name])
		for range writes {
			// Few distinct bytes, so keys share prefixes and get overwritten.
			key := make([]byte, 1+c.r.Intn(6))
			for i := range key {
				key[i] = []byte{0x00, 0x01, 0x2f, 0xff}[c.r.Intn(4)]
			}
			if c.r.Intn(4) == 0 {
				kv.Delete(key)
				delete(next[name], string(key))
				continue
			}
			value := make([]byte, c.r.Intn(40)) // sometimes empty
			c.r.Read(value)
			kv.Set(key, value)
			next[name][string(key)] = string(value)
		}
	}
	c.hashes = append(c.hashes, c.store.Commit().Hash)
	c.states = append(c.states, next)
}

func (c *chain) commitTo(height int) {
	for len(c.states) <= height {
		c.commit()
	}
}

func dump(t *testing.T, db dbm.DB) (keys, values [][]byte) {
	t.Helper()
	it, err := db.Iterator(nil, nil)
	require.NoError(t, err)
	defer it.Close()
	for ; it.Valid(); it.Next() {
		keys = append(keys, it.Key())
		values = append(values, it.Value())
	}
	require.NoError(t, it.Error())
	return keys, values
}

// requireImported checks every record in dst against the chain's own model.
func requireImported(t *testing.T, c *chain, dst dbm.DB, height int64) {
	t.Helper()
	want := map[string]string{}
	for store, records := range c.states[height] {
		var sum lthash.Summary
		for k, v := range records {
			want[string(flat.LiveKey(store, []byte(k)))] = v
			sum.Add(store, []byte(k), []byte(v))
		}
		want[string(flat.SummaryKey(store))] = string(sum[:])
	}
	res, err := Completed(dst)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, height, res.Height)
	require.Equal(t, c.hashes[height], res.AppHash)
	require.Len(t, res.Stores, len(c.states[height]))
	for _, s := range res.Stores {
		require.EqualValues(t, len(c.states[height][s.Name]), s.Records, s.Name)
	}
	keys, values := dump(t, dst)
	var meta []string
	for i, k := range keys {
		if k[0] == flat.NSMeta {
			meta = append(meta, string(k[1:]))
			continue
		}
		v, ok := want[string(k)]
		require.True(t, ok, "unexpected key %X", k)
		require.Equal(t, []byte(v), values[i], "key %X", k)
		delete(want, string(k))
	}
	require.Empty(t, want, "missing keys")
	require.Equal(t, []string{string(backfill.OldestKey()[1:]), metaComplete, metaSource}, meta)
	oldest, err := dst.Get(backfill.OldestKey())
	require.NoError(t, err)
	require.Equal(t, binary.BigEndian.AppendUint64(nil, uint64(height)), oldest)
}

func openPebble(t *testing.T, dir string, opts *pebble.Options) dbm.DB {
	t.Helper()
	db, err := dbm.NewPebbleDBWithOpts("test", dir, opts)
	require.NoError(t, err)
	return db
}

func fileSums(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	sums := map[string][32]byte{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		sums[path] = sha256.Sum256(raw)
		return err
	}))
	return sums
}

func TestImportFromEachEngine(t *testing.T) {
	engines := map[string]struct {
		open     func(dir string) (dbm.DB, error)
		readOnly func(dir string) (dbm.DB, error)
	}{
		"pebble": {
			open: func(dir string) (dbm.DB, error) { return dbm.NewPebbleDB("application", dir) },
			readOnly: func(dir string) (dbm.DB, error) {
				return dbm.NewPebbleDBWithOpts("application", dir, &pebble.Options{ReadOnly: true})
			},
		},
		"goleveldb": {
			open: func(dir string) (dbm.DB, error) { return dbm.NewGoLevelDB("application", dir) },
			readOnly: func(dir string) (dbm.DB, error) {
				return dbm.NewGoLevelDBWithOpts("application", dir, &opt.Options{ReadOnly: true})
			},
		},
	}
	for name, engine := range engines {
		for _, fast := range []bool{true, false} {
			dir := t.TempDir()
			db, err := engine.open(dir)
			require.NoError(t, err)
			c := newChain(t, db, fast)
			c.commitTo(12)
			require.NoError(t, db.Close())
			before := fileSums(t, dir)

			src, err := engine.readOnly(dir)
			require.NoError(t, err)
			for _, height := range []int64{0, 12, 5, 1} {
				t.Run(fmt.Sprintf("%s/fast=%t/height=%d", name, fast, height), func(t *testing.T) {
					dst := openPebble(t, t.TempDir(), &pebble.Options{})
					defer dst.Close()
					_, err := Import(context.Background(), src, dst, Options{Height: height, Workers: 3, shardRecords: testShard})
					require.NoError(t, err)
					if height == 0 {
						height = 12
					}
					requireImported(t, c, dst, height)
					again, err := Import(context.Background(), src, dst, Options{})
					require.NoError(t, err)
					require.Equal(t, height, again.Height)
				})
			}
			require.NoError(t, src.Close())
			require.Equal(t, before, fileSums(t, dir), "source files changed")
		}
	}
}

// The node keeps committing to the source while the import reads it, so the
// fast index leaves the imported height partway through.
func TestImportWhileSourceAdvances(t *testing.T) {
	db := openPebble(t, t.TempDir(), &pebble.Options{})
	defer db.Close()
	c := newChain(t, db, true)
	c.commitTo(10)
	dst := dbm.NewMemDB()
	_, err := Import(context.Background(), db, dst, Options{
		Workers: 1, shardRecords: testShard,
		Progress: func(Progress) { c.commit() },
	})
	require.NoError(t, err)
	require.Greater(t, len(c.states), 15)
	requireImported(t, c, dst, 10)
}

// cutSource cuts the power to disk at a chosen source read.
type cutSource struct {
	Source
	reads atomic.Int64
	at    int64
	cut   func()
}

func (s *cutSource) Get(key []byte) ([]byte, error) {
	if s.reads.Add(1) == s.at {
		s.cut()
	}
	return s.Source.Get(key)
}

// A power cut loses everything after the last sync. Cut at later and later
// points of the import, each time reopening what survived.
func TestResumeAfterPowerLoss(t *testing.T) {
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(10)
	disk := vfs.NewStrictMem()
	// Make the database directory itself durable, or every cut removes it.
	require.NoError(t, disk.MkdirAll("/test.db", 0o755))
	root, err := disk.OpenDir("/")
	require.NoError(t, err)
	require.NoError(t, root.Sync())
	require.NoError(t, root.Close())
	open := func() dbm.DB {
		// A small memtable makes flushes and log rotation happen mid-import.
		return openPebble(t, "/", &pebble.Options{FS: disk, MemTableSize: 16 << 10})
	}
	resumed := false                        // some run found finished subtrees
	for at := int64(1); ; at += 1 + at/50 { // every read of the copy phase
		dst := open()
		keys, _ := dump(t, dst)
		resumed = resumed || slices.ContainsFunc(keys, func(k []byte) bool {
			return bytes.HasPrefix(k, flat.MetaKey(metaShard))
		})
		ctx, cancel := context.WithCancel(context.Background())
		src := &cutSource{Source: c.db, at: at, cut: func() {
			disk.SetIgnoreSyncs(true)
			cancel()
		}}
		_, err := Import(ctx, src, dst, Options{Workers: 2, shardRecords: testShard})
		cancel()
		_ = dst.Close()
		if src.reads.Load() < at {
			require.NoError(t, err)
			require.Greater(t, at, int64(100))
			break
		}
		if err != nil {
			require.ErrorIs(t, err, context.Canceled)
		}
		disk.ResetToSyncedState()
		disk.SetIgnoreSyncs(false)
	}
	require.True(t, resumed)
	dst := open()
	defer dst.Close()
	requireImported(t, c, dst, 10)
}

// The test binary runs itself as the importer and kills itself partway.
func TestResumeAfterKill(t *testing.T) {
	const env = "FLAT_IMPORT_KILL_DIR"
	run := func(dir string, onProgress func()) error {
		src, err := dbm.NewPebbleDBWithOpts("application", dir, &pebble.Options{ReadOnly: true})
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := dbm.NewPebbleDB("test", dir)
		if err != nil {
			return err
		}
		defer dst.Close()
		_, err = Import(context.Background(), src, dst, Options{
			Workers: 2, shardRecords: testShard, Progress: func(Progress) { onProgress() },
		})
		return err
	}
	if dir := os.Getenv(env); dir != "" {
		reports := 0
		require.NoError(t, run(dir, func() {
			// Finished subtrees are reported first, so each run gets further.
			if reports++; reports%7 == 0 {
				_ = os.WriteFile(filepath.Join(dir, "killed"), nil, 0o600)
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			}
		}))
		return
	}

	dir := t.TempDir()
	db, err := dbm.NewPebbleDB("application", dir)
	require.NoError(t, err)
	c := newChain(t, db, true)
	c.commitTo(10)
	require.NoError(t, db.Close())
	for range 3 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestResumeAfterKill$")
		cmd.Env = append(os.Environ(), env+"="+dir)
		require.Error(t, cmd.Run())
		require.FileExists(t, filepath.Join(dir, "killed"))
	}
	require.NoError(t, run(dir, func() {}))
	dst, err := dbm.NewPebbleDB("test", dir)
	require.NoError(t, err)
	defer dst.Close()
	requireImported(t, c, dst, 10)
}

func flipLast(t *testing.T, db dbm.DB, key []byte) {
	t.Helper()
	v, err := db.Get(key)
	require.NoError(t, err)
	v = bytes.Clone(v)
	v[len(v)-1] ^= 1
	require.NoError(t, db.Set(key, v))
}

func firstKey(t *testing.T, db dbm.DB, prefix []byte) []byte {
	t.Helper()
	it, err := dbm.IteratePrefix(db, prefix)
	require.NoError(t, err)
	defer it.Close()
	require.True(t, it.Valid())
	return it.Key()
}

func recopied(res *Result) (n int64) {
	for _, s := range res.Stores {
		n += s.Recopied
	}
	return n
}

// The hashed tree is intact, so damage to anything else is repaired from it.
func TestImportRepairsFromTheTree(t *testing.T) {
	fast := []byte("s/k:wasm/f")
	live := flat.LiveKey("wasm", nil)
	for name, tc := range map[string]struct {
		source func(t *testing.T, src dbm.DB)
		flat   func(t *testing.T, dst dbm.DB) // after the copy
	}{
		"nothing": {},
		"fast index value": {source: func(t *testing.T, src dbm.DB) {
			// version 1, value of one byte
			require.NoError(t, src.Set(firstKey(t, src, fast), []byte{2, 1, 9}))
		}},
		"fast index encoding": {source: func(t *testing.T, src dbm.DB) {
			require.NoError(t, src.Set(firstKey(t, src, fast), []byte{2, 9}))
		}},
		"fast index entry missing": {source: func(t *testing.T, src dbm.DB) {
			require.NoError(t, src.Delete(firstKey(t, src, fast)))
		}},
		"fast index entry added": {source: func(t *testing.T, src dbm.DB) {
			require.NoError(t, src.Set(append(bytes.Clone(fast), bytes.Repeat([]byte{0xff}, 9)...), []byte{2, 1, 9}))
		}},
		"flat record added": {flat: func(t *testing.T, dst dbm.DB) {
			require.NoError(t, dst.Set(append(bytes.Clone(live), bytes.Repeat([]byte{0xff}, 9)...), []byte{1}))
		}},
		"flat record missing": {flat: func(t *testing.T, dst dbm.DB) {
			require.NoError(t, dst.Delete(firstKey(t, dst, live)))
		}},
		"flat record value": {flat: func(t *testing.T, dst dbm.DB) {
			require.NoError(t, dst.Set(firstKey(t, dst, live), bytes.Repeat([]byte{7}, 99)))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChain(t, dbm.NewMemDB(), true)
			c.commitTo(10)
			if tc.source != nil {
				tc.source(t, c.db)
			}
			dst := dbm.NewMemDB()
			res, err := Import(context.Background(), c.db, dst, Options{
				Workers: 1, shardRecords: testShard,
				Progress: func(p Progress) {
					if tc.flat != nil && p.Phase == "copy" && p.Done == p.Total {
						tc.flat(t, dst)
					}
				},
			})
			require.NoError(t, err)
			requireImported(t, c, dst, 10)
			want := int64(0) // a bad index entry costs one leaf read, not a new copy
			if tc.flat != nil {
				want = 1
			}
			require.Equal(t, want, recopied(res))
		})
	}
}

// Damage to the tree stops the import. Repairing the source is enough to
// finish it.
func TestImportStopsAtDamagedTree(t *testing.T) {
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(10)
	rootKey := append([]byte("s/k:wasm/r"), binary.BigEndian.AppendUint64(nil, 10)...)
	root, err := c.db.Get(rootKey)
	require.NoError(t, err)
	rootNode := append([]byte("s/k:wasm/n"), root...)
	tr, err := openTree(c.db, "wasm", 10, root)
	require.NoError(t, err)
	shards, _, err := tr.shards(testShard)
	require.NoError(t, err)
	// Below a subtree's root, so only the walk reaches it.
	inner, err := tr.node(shards[1].hash)
	require.NoError(t, err)
	deep := append([]byte("s/k:wasm/n"), inner.Left...)

	dst := dbm.NewMemDB()
	for _, key := range [][]byte{rootKey, rootNode, deep} {
		flipLast(t, c.db, key)
		_, err := Import(context.Background(), c.db, dst, Options{shardRecords: testShard})
		require.ErrorIs(t, err, flat.ErrCorrupt)
		res, err := Completed(dst)
		require.NoError(t, err)
		require.Nil(t, res)
		flipLast(t, c.db, key)
	}
	_, err = Import(context.Background(), c.db, dst, Options{shardRecords: testShard})
	require.NoError(t, err)
	requireImported(t, c, dst, 10)
}

// A binary with another subtree size finds markers for subtrees that share a
// first key with its own but hold other records.
func TestResumeWithAnotherShardSize(t *testing.T) {
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(10)
	for _, sizes := range [][2]int64{{200, 20}, {20, 200}} {
		for _, phase := range []string{"copy", "verify"} {
			dst := dbm.NewMemDB()
			ctx, cancel := context.WithCancel(context.Background())
			// Stops before the last subtree, or with every one verified.
			failing := &failingSync{DB: dst}
			_, err := Import(ctx, c.db, failing, Options{Workers: 1, shardRecords: sizes[0], Progress: func(p Progress) {
				if phase == "copy" && p.Done > p.Total/2 {
					cancel()
				}
			}})
			cancel()
			require.Error(t, err)
			_, err = Import(context.Background(), c.db, dst, Options{Workers: 1, shardRecords: sizes[1]})
			require.NoError(t, err)
			requireImported(t, c, dst, 10)
		}
	}
}

// failingSync refuses the synced batch that publishes an import.
type failingSync struct{ dbm.DB }

func (f *failingSync) NewBatch() dbm.Batch { return failingBatch{f.DB.NewBatch()} }

type failingBatch struct{ dbm.Batch }

func (failingBatch) WriteSync() error { return fs.ErrInvalid }

func TestImportRefusals(t *testing.T) {
	ctx := context.Background()
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(5)

	dst := dbm.NewMemDB()
	_, err := Import(ctx, c.db, dst, Options{Height: 9})
	require.ErrorIs(t, err, ErrIncomplete)
	keys, _ := dump(t, dst)
	require.Empty(t, keys, "a refused import must leave no trace")

	require.NoError(t, dst.Set([]byte("other"), []byte{1}))
	_, err = Import(ctx, c.db, dst, Options{})
	require.ErrorContains(t, err, "not empty")

	// Interrupted at 5, the import continues at 5 after the source moves on.
	dst = dbm.NewMemDB()
	stopped, cancel := context.WithCancel(ctx)
	_, err = Import(stopped, c.db, dst, Options{shardRecords: testShard, Progress: func(Progress) { cancel() }})
	require.ErrorIs(t, err, context.Canceled)
	c.commitTo(7)
	_, err = Import(ctx, c.db, dst, Options{Height: 7})
	require.ErrorContains(t, err, "holds an import of height 5")
	_, err = Import(ctx, c.db, dst, Options{shardRecords: testShard})
	require.NoError(t, err)
	requireImported(t, c, dst, 5)
	_, err = Import(ctx, c.db, dst, Options{Height: 7})
	require.ErrorContains(t, err, "holds an import of height 5")

	// Another chain's database cannot finish an import.
	dst = dbm.NewMemDB()
	stopped, cancel = context.WithCancel(ctx)
	_, err = Import(stopped, c.db, dst, Options{Height: 5, shardRecords: testShard, Progress: func(Progress) { cancel() }})
	require.ErrorIs(t, err, context.Canceled)
	other := newChain(t, dbm.NewMemDB(), true)
	other.r.Seed(8)
	other.commitTo(5)
	_, err = Import(ctx, other.db, dst, Options{})
	require.ErrorContains(t, err, "not the one this import started from")
	_, err = Import(ctx, c.db, dst, Options{shardRecords: testShard})
	require.NoError(t, err)
	_, err = Import(ctx, other.db, dst, Options{})
	require.ErrorContains(t, err, "not the one this import started from", "finished import")
}

func TestImportSkipsListedMemoryStores(t *testing.T) {
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(3)
	info, err := c.store.GetCommitInfo(3)
	require.NoError(t, err)
	info.StoreInfos = append(info.StoreInfos, storetypes.StoreInfo{Name: "mem_capability"})
	raw, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, c.db.Set([]byte("s/3"), raw))
	c.hashes[3] = info.Hash() // the listed name is part of the app hash

	dst := dbm.NewMemDB()
	_, err = Import(context.Background(), c.db, dst, Options{})
	require.NoError(t, err)
	requireImported(t, c, dst, 3)
}

func TestShardsCoverTheTreeInOrder(t *testing.T) {
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(10)
	info, err := c.store.GetCommitInfo(10)
	require.NoError(t, err)
	i := slices.IndexFunc(info.StoreInfos, func(s storetypes.StoreInfo) bool { return s.Name == "wasm" })
	tr, err := openTree(c.db, "wasm", 10, info.StoreInfos[i].CommitId.Hash)
	require.NoError(t, err)
	shards, _, err := tr.shards(testShard)
	require.NoError(t, err)
	require.Greater(t, len(shards), 3)
	require.Nil(t, shards[0].start)
	require.Nil(t, shards[len(shards)-1].end)
	var previous []byte
	var total int64
	for i, s := range shards {
		require.LessOrEqual(t, s.size, int64(testShard))
		if i > 0 {
			require.Equal(t, shards[i-1].end, s.start)
		}
		var walked, scanned [][]byte
		require.NoError(t, s.walk(context.Background(), func(k, _ []byte) error { walked = append(walked, k); return nil }))
		require.NoError(t, s.walkProven(context.Background(), func(k, _ []byte) error { scanned = append(scanned, k); return nil }))
		require.Equal(t, walked, scanned)
		require.EqualValues(t, s.size, len(walked))
		for _, k := range walked {
			require.True(t, previous == nil || bytes.Compare(previous, k) < 0)
			previous = k
		}
		total += s.size
	}
	require.EqualValues(t, len(c.states[10]["wasm"]), total)
}

// Hold the first child read until its sibling is also in flight. This
// exercises parallel discovery even when one store has all the records.
type siblingReads struct {
	Source
	ctx   context.Context
	reads atomic.Int32
	both  chan struct{}
}

func (s *siblingReads) Get(key []byte) ([]byte, error) {
	switch s.reads.Add(1) {
	case 2: // first read was the root
		select {
		case <-s.both:
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	case 3:
		close(s.both)
	}
	return s.Source.Get(key)
}

func TestParallelDiscovery(t *testing.T) {
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(10)
	root, err := c.db.Get(binary.BigEndian.AppendUint64([]byte("s/k:wasm/r"), 10))
	require.NoError(t, err)
	tr, err := openTree(c.db, "wasm", 10, root)
	require.NoError(t, err)
	serial, count, err := tr.shards(testShard)
	require.NoError(t, err)
	require.Greater(t, len(serial), 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tr.src = &siblingReads{Source: c.db, ctx: ctx, both: make(chan struct{})}
	var pool errgroup.Group
	pool.SetLimit(2)
	var parallel []shard
	var total int64
	pool.Go(func() error {
		var err error
		parallel, total, err = tr.split(ctx, testShard, nil, &pool)
		return err
	})
	require.NoError(t, pool.Wait())
	require.Equal(t, count, total)
	require.Equal(t, serial, parallel)
}

func TestImportWorkerOrder(t *testing.T) {
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(10)
	var want *Result
	for _, workers := range []int{1, 2, 4, 8, 16, 0} {
		dst := dbm.NewMemDB()
		got, err := Import(t.Context(), c.db, dst, Options{Workers: workers, shardRecords: testShard})
		require.NoError(t, err)
		requireImported(t, c, dst, 10)
		if want == nil {
			want = got
		}
		require.Equal(t, want, got)
		require.NoError(t, dst.Close())
	}
}

// Block every store at its root so the worker count is observable without
// sleeps or assumptions about the scheduler. Fail just the first reader.
type heldRoots struct {
	Source
	started atomic.Int32
	release chan struct{}
}

func (s *heldRoots) Get(key []byte) ([]byte, error) {
	if bytes.HasPrefix(key, []byte("s/k:")) && len(key) >= 9 && key[len(key)-9] == 'r' {
		first := s.started.Add(1) == 1
		<-s.release
		if first {
			return nil, fs.ErrPermission
		}
	}
	return s.Source.Get(key)
}

func TestImportDiscoveryFailure(t *testing.T) {
	db := dbm.NewMemDB()
	store := rootmulti.NewStore(db, log.NewNopLogger())
	for i := range 32 {
		key := storetypes.NewKVStoreKey(fmt.Sprintf("store%d", i))
		store.MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, store.LoadLatestVersion())
	id := store.Commit()
	for _, workers := range []int{0, 1, 2, 4, 8, 16} {
		t.Run(fmt.Sprint(workers), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := &heldRoots{Source: db, release: make(chan struct{})}
				dst := dbm.NewMemDB()
				done := make(chan error, 1)
				go func() {
					_, err := Import(t.Context(), src, dst, Options{Workers: workers})
					done <- err
				}()
				synctest.Wait()
				started := src.started.Load()
				close(src.release)
				require.ErrorIs(t, <-done, fs.ErrPermission)
				want := workers
				if want == 0 {
					want = 16
				}
				require.EqualValues(t, want, started)
				result, err := Completed(dst)
				require.NoError(t, err)
				require.Nil(t, result)
				result, err = Import(t.Context(), db, dst, Options{Workers: workers})
				require.NoError(t, err)
				require.Equal(t, id.Hash, result.AppHash)
			})
		})
	}
}
