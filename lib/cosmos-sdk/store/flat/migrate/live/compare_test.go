//go:build pebbledb

package live

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	levelerrors "github.com/syndtr/goleveldb/leveldb/errors"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// follower is a chain on IAVL and a flat copy that commits the same blocks.
type follower struct {
	*chain
	t    testing.TB
	flat *pebble.DB
	copy *multi.Store
}

type write struct {
	store, key string
	value      []byte // nil deletes
	missed     bool   // the copy does not get it
}

func newFollower(t *testing.T, height int, pruning pruningtypes.PruningOptions) *follower {
	db := openPebble(t, t.TempDir(), &pebble.Options{})
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	c := newChain(t, db, true)
	c.commitTo(height)
	c.store.SetPruning(pruning)
	return follow(t, c, pruning)
}

func follow(t testing.TB, c *chain, pruning pruningtypes.PruningOptions) *follower {
	dst, err := dbm.NewPebbleDBWithOpts("flat", t.TempDir(), &pebble.Options{})
	require.NoError(t, err)
	res, err := Import(t.Context(), c.db, dst, Options{})
	require.NoError(t, err)
	f := &follower{chain: c, t: t, flat: dst.DB()}
	_, err = multi.Adopt(f.flat, res.Height, res.Timestamp)
	require.NoError(t, err)
	f.copy = multi.NewStore(f.flat, log.NewNopLogger())
	for _, key := range c.keys {
		f.copy.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	}
	f.copy.SetPruning(pruning)
	require.NoError(t, f.copy.LoadLatestVersion())
	t.Cleanup(func() {
		require.NoError(t, f.copy.Close())
		require.NoError(t, dst.Close())
	})
	return f
}

// block commits writes on both sides and returns the height.
func (f *follower) block(writes ...write) int64 {
	apply := func(ms types.CacheMultiStore, w write) {
		if store := ms.GetKVStore(f.keys[w.store]); w.value == nil {
			store.Delete([]byte(w.key))
		} else {
			store.Set([]byte(w.key), w.value)
		}
	}
	source, copied := f.store.CacheMultiStore(), f.copy.CacheMultiStore()
	for _, w := range writes {
		apply(source, w)
		if !w.missed {
			apply(copied, w)
		}
	}
	source.Write()
	height := f.store.Commit().Version
	copied.Write()
	f.copy.SetCommitHeader(tmproto.Header{Height: height})
	require.Equal(f.t, height, f.copy.Commit().Version)
	return height
}

// random returns the writes of an ordinary block.
func random(r *rand.Rand) (out []write) {
	for _, store := range []string{"bank", "wasm"} {
		for range 30 {
			w := write{store: store, key: string([]byte{byte(r.Intn(3)), byte(r.Intn(20))})}
			if r.Intn(4) > 0 {
				w.value = make([]byte, r.Intn(30))
				r.Read(w.value)
			}
			out = append(out, w)
		}
	}
	return out
}

func (f *follower) compare(src Source, height int64) error {
	_, err := Compare(f.t.Context(), src, f.flat, height, CompareOptions{Workers: 2, shardRecords: testShard})
	return err
}

// checkpoint pins the source's current files and returns their height.
func (f *follower) checkpoint() (Source, int64) {
	dir := f.t.TempDir()
	require.NoError(f.t, f.db.(*dbm.PebbleDB).DB().Checkpoint(filepath.Join(dir, "source.db"), pebble.WithFlushedWAL()))
	src, err := dbm.NewPebbleDBWithOpts("source", dir, &pebble.Options{ReadOnly: true})
	require.NoError(f.t, err)
	f.t.Cleanup(func() { require.NoError(f.t, src.Close()) })
	return src, rootmulti.GetLatestVersion(src)
}

func present(value string) flat.Value { return flat.Value{Present: true, Bytes: []byte(value)} }

func TestCompareFindsWhatTheCopyMissed(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	all := []struct {
		write
		want KeyDifference
	}{
		{write{"bank", "\x02planted", []byte("new"), true}, KeyDifference{Source: present("new")}},
		{write{"bank2", "overwritten", []byte("new"), true}, KeyDifference{Source: present("new"), Copy: present("old")}},
		{write{"empty", "e", []byte{}, true}, KeyDifference{Source: present("")}},
		{write{"wasm", "\x02deleted", nil, true}, KeyDifference{Copy: present("old")}},
	}
	setup := func(t *testing.T) *follower {
		f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
		require.NoError(t, f.compare(f.db, 3), "the import itself")
		f.block(write{"bank2", "overwritten", []byte("old"), false}, write{"wasm", "\x02deleted", []byte("old"), false})
		return f
	}
	check := func(t *testing.T, err error, height int64, planted ...int) {
		var diff *Difference
		require.ErrorAs(t, err, &diff)
		require.Equal(t, height, diff.Height)
		require.Len(t, diff.Stores, len(planted), "%v", err)
		for i, p := range planted {
			want := all[p].want
			want.Key = []byte(all[p].key)
			got := diff.Stores[i]
			require.Equal(t, all[p].store, got.Store)
			require.Len(t, got.Keys, 1)
			require.Equal(t, want.Key, got.Keys[0].Key)
			require.Equal(t, want.Source.Present, got.Keys[0].Source.Present)
			require.Equal(t, want.Copy.Present, got.Keys[0].Copy.Present)
			require.Equal(t, string(want.Source.Bytes), string(got.Keys[0].Source.Bytes))
			require.Equal(t, string(want.Copy.Bytes), string(got.Keys[0].Copy.Bytes))
			require.ErrorContains(t, err, fmt.Sprintf("store %q", got.Store))
		}
	}
	for i, p := range all {
		t.Run(p.store, func(t *testing.T) {
			f := setup(t)
			clean := f.block(random(r)...)
			height := f.block(append(random(r), p.write)...)
			check(t, f.compare(f.db, height), height, i)
			// The copy has moved on, and the height is read through its history.
			f.block(random(r)...)
			f.block(write{p.store, p.key, []byte("later"), false})
			check(t, f.compare(f.db, height), height, i)
			require.NoError(t, f.compare(f.db, clean), "before the fault")
			require.NoError(t, f.compare(f.db, height+2), "the key was written again")
		})
	}
	t.Run("together", func(t *testing.T) {
		f := setup(t)
		height := f.block(all[0].write, all[1].write, all[2].write, all[3].write)
		check(t, f.compare(f.db, height), height, 0, 1, 2, 3)
	})
	t.Run("many", func(t *testing.T) {
		f := setup(t)
		var writes []write
		for i := range 3 * maxKeys {
			writes = append(writes, write{"empty", fmt.Sprintf("%02d", i), []byte("x"), true})
		}
		var diff *Difference
		require.ErrorAs(t, f.compare(f.db, f.block(writes...)), &diff)
		require.Len(t, diff.Stores[0].Keys, maxKeys)
		require.Equal(t, "00", string(diff.Stores[0].Keys[0].Key))
	})
}

// A running node commits and prunes on both sides while each comparison reads.
func TestCompareWhileCommitting(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewCustomPruningOptions(2, 10))
	stop, stopped := make(chan struct{}), make(chan struct{})
	var tip atomic.Int64
	tip.Store(3)
	go func() {
		defer close(stopped)
		for r := rand.New(rand.NewSource(2)); ; {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				tip.Store(f.block(random(r)...))
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	compared := 0
	for range 30 {
		src, height := f.checkpoint()
		require.Eventually(t, func() bool { return tip.Load() >= height }, time.Minute, 100*time.Microsecond)
		err := f.compare(src, height)
		if errors.Is(err, flat.ErrPruned) {
			continue // the copy passed the height before Compare pinned it
		}
		require.NoError(t, err)
		compared++
	}
	require.Greater(t, compared, 5)
}

// hooked calls hook before the first read of a tree node.
type hooked struct {
	Source
	reads atomic.Int64
	hook  func(read int64) error
}

func (h *hooked) Get(key []byte) ([]byte, error) {
	if err := h.hook(h.reads.Add(1)); err != nil {
		return nil, err
	}
	return h.Source.Get(key)
}

// The copy prunes the height after Compare has started, and the second pass
// still names the key.
func TestComparePinsTheCopy(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewCustomPruningOptions(2, 10))
	r := rand.New(rand.NewSource(3))
	f.block(write{"bank", "\x02planted", []byte("new"), true})
	src, height := f.checkpoint()
	h := &hooked{Source: src, hook: func(read int64) error {
		if read == 3 {
			for range 30 {
				f.block(append(random(r), write{"bank", "\x02planted", []byte("later"), false})...)
			}
			require.Eventually(t, func() bool {
				reader, err := history.NewReader(f.flat, height)
				if err == nil {
					_ = reader.Close()
				}
				return errors.Is(err, flat.ErrPruned)
			}, time.Minute, time.Millisecond)
		}
		return nil
	}}
	_, err := Compare(t.Context(), h, f.flat, height, CompareOptions{})
	var diff *Difference
	require.ErrorAs(t, err, &diff)
	require.Len(t, diff.Stores, 1)
	require.Len(t, diff.Stores[0].Keys, 1)
	require.Equal(t, "\x02planted", string(diff.Stores[0].Keys[0].Key))
	require.False(t, diff.Stores[0].Keys[0].Copy.Present)
}

// Failed reads, cancellation and a damaged source are not differences.
func TestCompareOtherErrors(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	run := func(ctx context.Context, height int64, hook func(int64) error) (reads int64, err error) {
		h := &hooked{Source: f.db, hook: hook}
		_, err = Compare(ctx, h, f.flat, height, CompareOptions{shardRecords: testShard})
		var diff *Difference
		require.False(t, errors.As(err, &diff), "%v", err)
		return h.reads.Load(), err
	}
	total, err := run(t.Context(), 3, func(int64) error { return nil })
	require.NoError(t, err)

	planted := errors.New("planted")
	for _, at := range []int64{1, 2, total / 2, total} {
		_, err = run(t.Context(), 3, func(read int64) error {
			if read == at {
				return planted
			}
			return nil
		})
		require.ErrorIs(t, err, planted)
	}
	ctx, cancel := context.WithCancel(t.Context())
	reads, err := run(ctx, 3, func(read int64) error {
		if read == total/2 {
			cancel()
		}
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, reads, total/2+20)
	_, err = run(t.Context(), 4, func(int64) error { return nil })
	require.ErrorIs(t, err, flat.ErrFutureHeight)

	node, err := f.db.Iterator([]byte("s/k:bank/n"), []byte("s/k:bank/o"))
	require.NoError(t, err)
	var keys, values [][]byte
	for ; node.Valid(); node.Next() {
		keys, values = append(keys, slices.Clone(node.Key())), append(values, slices.Clone(node.Value()))
	}
	require.NoError(t, node.Close())
	for i, key := range keys {
		values[i][len(values[i])-1] ^= 1
		require.NoError(t, f.db.Set(key, values[i]))
	}
	_, err = run(t.Context(), 3, func(int64) error { return nil })
	require.ErrorIs(t, err, flat.ErrCorrupt)
}

func TestAuditLimitsItsReads(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	h := &hooked{Source: f.db, hook: func(int64) error { return nil }}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src := LimitReads(ctx, h, rate.NewLimiter(2000, 1))
	begun := time.Now()
	_, _, err := Audit(ctx, src, f.flat, 3)
	require.NoError(t, err)
	reads := h.reads.Load()
	require.Greater(t, reads, int64(1))
	require.GreaterOrEqual(t, time.Since(begun), time.Duration(reads-1)*time.Second/2000)
	cancel()
	_, _, err = Audit(ctx, src, f.flat, 3)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, reads, h.reads.Load())
}

func TestCompareLimitsItsReads(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	h := &hooked{Source: f.db, hook: func(int64) error { return nil }}
	begun := time.Now()
	_, err := Compare(t.Context(), h, f.flat, 3, CompareOptions{Workers: 4, Limiter: rate.NewLimiter(2000, 1)})
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(begun), time.Duration(h.reads.Load()-1)*time.Second/2000)
}

func TestCompareReportsProgress(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	var calls []Progress // unguarded, so -race fails if two calls overlap
	records, err := Compare(t.Context(), f.db, f.flat, 3, CompareOptions{
		Workers: 4, shardRecords: testShard, Progress: func(p Progress) { calls = append(calls, p) },
	})
	require.NoError(t, err)
	require.Greater(t, len(calls), 1)
	var done int64
	for _, p := range calls {
		require.Equal(t, "compare", p.Phase)
		require.Greater(t, p.Done, done)
		require.Equal(t, records, p.Total)
		done = p.Done
	}
	require.Equal(t, records, done)
}

// BenchmarkCompare reads 1M records of 32-byte keys and 100-byte values.
func BenchmarkCompare(b *testing.B) {
	const records = 1_000_000
	db, err := dbm.NewPebbleDBWithOpts("application", b.TempDir(), &pebble.Options{})
	require.NoError(b, err)
	defer db.Close()
	c := &chain{db: db, store: rootmulti.NewStore(db, log.NewNopLogger()), keys: map[string]*types.KVStoreKey{
		"bank": types.NewKVStoreKey("bank"),
	}}
	c.store.MountStoreWithDB(c.keys["bank"], types.StoreTypeIAVL, nil)
	require.NoError(b, c.store.LoadLatestVersion())
	r := rand.New(rand.NewSource(4))
	key, value := make([]byte, 32), make([]byte, 100)
	for i := range records {
		r.Read(key)
		r.Read(value)
		c.store.GetKVStore(c.keys["bank"]).Set(slices.Clone(key), slices.Clone(value))
		if i%100_000 == 99_999 {
			c.store.Commit()
		}
	}
	f := follow(b, c, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	height := c.store.LastCommitID().Version
	c.store = nil // its cached trees are not Compare's memory
	for _, workers := range []int{1, 4} {
		b.Run(fmt.Sprintf("workers=%d", workers), func(b *testing.B) {
			runtime.GC()
			var before, now runtime.MemStats
			runtime.ReadMemStats(&before)
			var peak atomic.Uint64
			ctx, cancel := context.WithCancel(b.Context())
			sampled := make(chan struct{})
			go func() {
				defer close(sampled)
				for ctx.Err() == nil {
					runtime.ReadMemStats(&now)
					peak.Store(max(peak.Load(), now.HeapAlloc))
					time.Sleep(20 * time.Millisecond)
				}
			}()
			for b.Loop() {
				read, err := Compare(b.Context(), db, f.flat, height, CompareOptions{Workers: workers})
				require.NoError(b, err)
				require.EqualValues(b, records, read)
			}
			cancel()
			<-sampled
			b.ReportMetric(float64(records*b.N)/b.Elapsed().Seconds(), "records/s")
			b.ReportMetric(float64(max(peak.Load(), before.HeapAlloc)-before.HeapAlloc)/(1<<20), "peak-MiB")
		})
	}
}

func TestAuditReadsImportedRecords(t *testing.T) {
	for _, fault := range []string{"missing", "extra", "changed", "clean"} {
		t.Run(fault, func(t *testing.T) {
			f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
			var key string
			for k := range f.states[3]["wasm"] {
				key = k
				break
			}
			physical := flat.LiveKey("wasm", []byte(key))
			switch fault {
			case "missing":
				require.NoError(t, f.flat.Delete(physical, pebble.Sync))
			case "extra":
				require.NoError(t, f.flat.Set(flat.LiveKey("empty", []byte("extra")), nil, pebble.Sync))
			case "changed":
				require.NoError(t, f.flat.Set(physical, []byte("tampered"), pebble.Sync))
			case "clean":
				f.block(write{store: "wasm", key: key}, write{store: "empty", key: "new", value: []byte("later")})
			}
			// Saved summaries alone cannot distinguish these cases.
			require.NoError(t, f.compare(f.db, 3))
			hash, counts, err := Audit(t.Context(), f.db, f.flat, 3)
			if fault != "clean" {
				var diff *Difference
				require.ErrorAs(t, err, &diff)
				require.Len(t, diff.Stores[0].Keys, 1)
				return
			}
			require.NoError(t, err)
			require.Equal(t, f.hashes[3], hash)
			require.Len(t, counts, len(f.states[3]))
			for store, records := range f.states[3] {
				require.Contains(t, counts, store)
				require.EqualValues(t, len(records), counts[store])
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, _, err = Audit(ctx, f.db, f.flat, 3)
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestAuditDamagedIAVL(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	branches, leaves := liveNodes(t, f.db, []string{"wasm"}, 3)
	counts := countReads(f.db)
	_, err := Import(t.Context(), counts, dbm.NewMemDB(), Options{Height: 3})
	require.NoError(t, err)
	// Choose a leaf whose index entry independently proved its contents.
	var leaf string
	for k := range leaves {
		if counts.reads[k] == 0 {
			leaf = k
			break
		}
	}
	require.NotEmpty(t, leaf)
	require.NoError(t, f.db.Delete([]byte(leaf)))
	require.Error(t, f.compare(f.db, 3))
	var events []AuditStatus
	retry := func(store string, status AuditStatus) {
		if store == "wasm" {
			events = append(events, status)
		}
	}
	hash, _, err := AuditWithRetry(t.Context(), f.db, f.flat, 3, retry)
	require.Equal(t, []AuditStatus{Suspect, Resolved}, events)
	require.NoError(t, err)
	require.Equal(t, f.hashes[3], hash)
	// Now bank fails before wasm. The index still recovers wasm, but
	// its success must not release a signer waiting on bank.
	bank, _ := liveNodes(t, f.db, []string{"bank"}, 3)
	for key := range bank {
		data, err := f.db.Get([]byte(key))
		require.NoError(t, err)
		require.NoError(t, f.db.Delete([]byte(key)))
		events = nil
		_, counts, err := AuditWithRetry(t.Context(), f.db, f.flat, 3, retry)
		require.ErrorIs(t, err, ErrSourceDamage)
		require.Contains(t, counts, "wasm")
		require.NotContains(t, counts, "bank")
		require.Equal(t, []AuditStatus{Suspect}, events)
		require.NoError(t, f.db.Set([]byte(key), data))
		break
	}
	require.NotEmpty(t, bank)
	// An unavailable branch has no such substitute. This cannot indict flat.
	for key := range branches {
		require.NoError(t, f.db.Delete([]byte(key)))
		break
	}
	events = nil
	_, _, err = AuditWithRetry(t.Context(), f.db, f.flat, 3, retry)
	require.Equal(t, []AuditStatus{Suspect, SourceDamaged}, events)
	require.ErrorIs(t, err, ErrIncomplete)
	require.ErrorIs(t, err, ErrSourceDamage)
	require.NotErrorIs(t, err, ErrCopyCorrupt)
	var diff *Difference
	require.False(t, errors.As(err, &diff))
}

func TestAuditConfirmsStoreDamage(t *testing.T) {
	a := copyRead("bank", fmt.Errorf("first table: %w", flat.ErrCorrupt))
	b := copyRead("bank", fmt.Errorf("another table: %w", flat.ErrCorrupt))
	require.ErrorIs(t, a, ErrCopyCorrupt)
	require.True(t, SameDamage(a, b))
	require.False(t, SameDamage(a, copyRead("wasm", flat.ErrCorrupt)))
	require.False(t, SameDamage(a, context.Canceled))
}

func TestAuditContinuesPastSourceDamage(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	branches, _ := liveNodes(t, f.db, []string{"bank"}, 3)
	for key := range branches {
		require.NoError(t, f.db.Delete([]byte(key)))
		break
	}
	_, counts, err := Audit(t.Context(), f.db, f.flat, 3)
	require.ErrorIs(t, err, ErrIncomplete)
	require.ErrorIs(t, err, ErrSourceDamage)
	require.NotContains(t, counts, "bank")
	for _, store := range []string{"empty", "wasm", "bank2"} {
		require.Contains(t, counts, store)
	}
	require.ErrorContains(t, err, "bank:")
	require.NoError(t, f.flat.Set(flat.LiveKey("wasm", []byte("extra")), []byte("planted"), pebble.Sync))
	_, _, err = Audit(t.Context(), f.db, f.flat, 3)
	var diff *Difference
	require.ErrorAs(t, err, &diff)
	require.Equal(t, "wasm", diff.Stores[0].Store)
	require.NotErrorIs(t, err, ErrSourceDamage)
}

func TestAuditMissingRoot(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	key := binary.BigEndian.AppendUint64([]byte("s/k:wasm/r"), 3)
	require.NoError(t, f.db.Delete(key))
	_, counts, err := Audit(t.Context(), f.db, f.flat, 3)
	require.ErrorIs(t, err, ErrSourceDamage)
	require.ErrorIs(t, err, ErrIncomplete)
	require.NotErrorIs(t, err, ErrCopyCorrupt)
	require.NotContains(t, counts, "wasm")
	require.Contains(t, counts, "bank")
}

type auditFault struct {
	Source
	key   []byte
	value []byte
	err   error
	reads int
	once  bool
}

func (f *auditFault) Get(key []byte) ([]byte, error) {
	if string(key) == string(f.key) {
		f.reads++
		if !f.once || f.reads == 1 {
			return f.value, f.err
		}
	}
	return f.Source.Get(key)
}

func TestAuditSourceConfirmation(t *testing.T) {
	f := newFollower(t, 3, pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	root := binary.BigEndian.AppendUint64([]byte("s/k:wasm/r"), 3)
	hash, err := f.db.Get(root)
	require.NoError(t, err)
	require.NotEmpty(t, hash)
	bad := fmt.Errorf("reading table: %w", &levelerrors.ErrCorrupted{Err: errors.New("checksum mismatch")})
	for name, fault := range map[string]auditFault{
		"missing-commit":   {key: []byte("s/3")},
		"malformed-commit": {key: []byte("s/3"), value: []byte{0xff}},
		"wrong-root":       {key: root, value: []byte("wrong")},
		"level-commit":     {key: []byte("s/3"), err: bad},
		"level-root":       {key: root, err: bad},
		"level-node":       {key: append([]byte("s/k:wasm/n"), hash...), err: bad},
	} {
		t.Run(name, func(t *testing.T) {
			fault.Source = f.db
			_, _, err := Audit(t.Context(), &fault, f.flat, 3)
			require.ErrorIs(t, err, ErrSourceDamage)
			require.NotErrorIs(t, err, ErrCopyCorrupt)
			require.GreaterOrEqual(t, fault.reads, 2)
			fault.once, fault.reads = true, 0
			got, _, err := Audit(t.Context(), &fault, f.flat, 3)
			require.NoError(t, err)
			require.Equal(t, f.hashes[3], got)
		})
	}
}
