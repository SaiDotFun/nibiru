package prune

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
)

type recordID struct{ store, key string }

type state map[recordID]string

// chain writes random blocks and remembers the full state at every height.
type chain struct {
	db     *pebble.DB
	rng    *rand.Rand
	states []state // by height; states[0] is empty
}

func openDB(t testing.TB, fs vfs.FS) *pebble.DB {
	t.Helper()
	// A strict file system forgets the directory itself unless its parent is
	// synced.
	require.NoError(t, fs.MkdirAll("db", 0o755))
	root, err := fs.OpenDir("")
	require.NoError(t, err)
	require.NoError(t, root.Sync())
	require.NoError(t, root.Close())
	db, err := pebble.Open("db", &pebble.Options{FS: fs, Logger: quiet{}})
	require.NoError(t, err)
	return db
}

type quiet struct{}

func (quiet) Infof(string, ...any)      {}
func (quiet) Fatalf(f string, a ...any) { panic(fmt.Sprintf(f, a...)) }

func newChain(db *pebble.DB, seed int64) *chain {
	return &chain{db: db, rng: rand.New(rand.NewSource(seed)), states: []state{{}}}
}

func (c *chain) tip() int64 { return int64(len(c.states) - 1) }

// commit writes one block in one synced batch: live records, reverse records
// and the changed-key list.
func (c *chain) commit(t testing.TB) int64 {
	t.Helper()
	old := c.states[c.tip()]
	next := maps.Clone(old)
	for range c.rng.Intn(12) {
		id := recordID{
			store: []string{"bank", "evm", "e\x00vm"}[c.rng.Intn(3)],
			key:   []string{"", "a", "a\x00", "a\x00\x01", "ab", "\xff\xff", "z"}[c.rng.Intn(7)],
		}
		if c.rng.Intn(4) == 0 {
			delete(next, id)
		} else {
			next[id] = []string{"", "\x00", fmt.Sprint(c.rng.Int63())}[c.rng.Intn(3)]
		}
	}
	height := c.tip() + 1
	batch := c.db.NewBatch()
	defer batch.Close()
	ids := maps.Clone(old)
	maps.Copy(ids, next)
	for id := range ids {
		before, had := old[id]
		after, has := next[id]
		if had == has && before == after {
			continue
		}
		key := []byte(id.key)
		prior := flat.EncodeValue(flat.Value{Present: had, Bytes: []byte(before)})
		require.NoError(t, batch.Set(flat.HistoryKey(id.store, key, height), prior, nil))
		require.NoError(t, batch.Set(flat.ChangedKey(height, id.store, key), nil, nil))
		if has {
			require.NoError(t, batch.Set(flat.LiveKey(id.store, key), []byte(after), nil))
		} else {
			require.NoError(t, batch.Delete(flat.LiveKey(id.store, key), nil))
		}
	}
	require.NoError(t, batch.Set(flat.SummaryKey("bank"), fmt.Appendf(nil, "summary %d", height), nil))
	require.NoError(t, batch.Set(history.CommitInfoKey(height), []byte("info"), nil))
	require.NoError(t, batch.Set(history.LatestKey(), []byte("latest"), nil))
	require.NoError(t, batch.Commit(pebble.Sync))
	c.states = append(c.states, next)
	return height
}

// get reads one key at height from r: the first reverse record above height,
// or else the live record.
func get(t testing.TB, r pebble.Reader, id recordID, height int64) (string, bool) {
	t.Helper()
	iter, err := r.NewIter(&pebble.IterOptions{
		LowerBound: flat.HistoryKey(id.store, []byte(id.key), height+1),
		UpperBound: append(flat.HistoryKey(id.store, []byte(id.key), 1<<62), 0),
	})
	require.NoError(t, err)
	defer iter.Close()
	if iter.First() {
		value, err := flat.DecodeValue(iter.Value())
		require.NoError(t, err)
		return string(value.Bytes), value.Present
	}
	require.NoError(t, iter.Error())
	bz, closer, err := r.Get(flat.LiveKey(id.store, []byte(id.key)))
	if errors.Is(err, pebble.ErrNotFound) {
		return "", false
	}
	require.NoError(t, err)
	defer closer.Close()
	return string(bz), true
}

// requireReadable checks every key ever written at every height from the
// cutoff in r to the chain's tip when r was opened.
func (c *chain) requireReadable(t testing.TB, r pebble.Reader, from, to int64) {
	t.Helper()
	ids := state{}
	for _, s := range c.states {
		maps.Copy(ids, s)
	}
	for height := from; height <= to; height++ {
		for id := range ids {
			want, has := c.states[height][id]
			got, ok := get(t, r, id, height)
			require.Equal(t, has, ok, "height %d, %q", height, id)
			require.Equal(t, want, got, "height %d, %q", height, id)
		}
	}
}

func dump(t testing.TB, r pebble.Reader, namespace byte) map[string]string {
	t.Helper()
	iter, err := r.NewIter(&pebble.IterOptions{
		LowerBound: []byte{namespace}, UpperBound: []byte{namespace + 1},
	})
	require.NoError(t, err)
	defer iter.Close()
	out := map[string]string{}
	for iter.First(); iter.Valid(); iter.Next() {
		out[string(iter.Key())] = string(iter.Value())
	}
	require.NoError(t, iter.Error())
	return out
}

// requireOnlyAbove checks that reverse records and list entries still match one
// to one, and that none is left at or below cutoff.
func requireOnlyAbove(t testing.TB, r pebble.Reader, cutoff int64) {
	t.Helper()
	history := dump(t, r, flat.NSHistory)
	changed := dump(t, r, flat.NSChanged)
	require.Len(t, history, len(changed))
	for entry := range changed {
		require.Greater(t, int64(binary.BigEndian.Uint64([]byte(entry)[1:9])), cutoff)
		key, err := HistoryKeyOf([]byte(entry))
		require.NoError(t, err)
		require.Contains(t, history, string(key))
	}
}

func newPruner(
	t testing.TB, db *pebble.DB, opts pruningtypes.PruningOptions, snapshotInterval uint64,
) *Pruner {
	t.Helper()
	p, err := New(db, opts, snapshotInterval)
	require.NoError(t, err)
	p.batchBytes = 200 // a few records, so that every pass needs many batches
	t.Cleanup(p.Close)
	return p
}

func custom(keepRecent, interval uint64) pruningtypes.PruningOptions {
	return pruningtypes.NewCustomPruningOptions(keepRecent, interval)
}

func TestPruneKeepsRetainedHeightsAndLiveState(t *testing.T) {
	for seed := range int64(20) {
		db := openDB(t, vfs.NewMem())
		c := newChain(db, seed)
		p := newPruner(t, db, custom(uint64(c.rng.Intn(20)), 10), 0)
		for range 6 {
			for range 1 + c.rng.Intn(15) {
				c.commit(t)
			}
			live, summary := dump(t, db, flat.NSLive), dump(t, db, flat.NSSummary)

			_, err := p.Prune(context.Background(), c.tip())
			require.NoError(t, err)

			cutoff, err := Cutoff(db)
			require.NoError(t, err)
			require.Equal(t, max(0, c.tip()-int64(p.opts.KeepRecent)), cutoff)
			requireOnlyAbove(t, db, cutoff)
			c.requireReadable(t, db, cutoff, c.tip())
			require.Equal(t, live, dump(t, db, flat.NSLive))
			require.Equal(t, summary, dump(t, db, flat.NSSummary))
		}
		require.NoError(t, db.Close())
	}
}

// The existing manager decides per height which versions to delete. Every
// height it keeps must stay readable, and without snapshots the kept ranges
// must be identical.
func TestSettingsMatchExistingManager(t *testing.T) {
	for _, opts := range []pruningtypes.PruningOptions{
		pruningtypes.NewPruningOptions(pruningtypes.PruningDefault),
		pruningtypes.NewPruningOptions(pruningtypes.PruningEverything),
		pruningtypes.NewPruningOptions(pruningtypes.PruningNothing),
		custom(0, 10), custom(3, 10), custom(25, 15), custom(1<<63, 10),
	} {
		manager := pruning.NewManager(dbm.NewMemDB(), log.NewNopLogger())
		manager.SetOptions(opts)
		oldest := int64(1) // oldest height the manager has not deleted
		cutoff := int64(1)
		for tip := int64(1); tip <= 100; tip++ {
			if opts.KeepRecent < 1<<63 { // the manager overflows on this one
				manager.HandleHeight(tip - 1)
			}
			if !manager.ShouldPruneAtHeight(tip) {
				continue
			}
			heights, err := manager.GetFlushAndResetPruningHeights()
			require.NoError(t, err)
			for _, height := range heights {
				require.Equal(t, oldest, height)
				oldest++
			}
			cutoff = max(cutoff, oldestKept(opts, tip))
			require.Equal(t, oldest, cutoff, "%+v at tip %d", opts, tip)
		}
	}
}

func TestSnapshotAndPinHoldHeights(t *testing.T) {
	db := openDB(t, vfs.NewMem())
	defer db.Close()
	c := newChain(db, 1)
	p := newPruner(t, db, custom(2, 10), 15)
	prune := func(want int64) {
		t.Helper()
		_, err := p.Prune(context.Background(), c.tip())
		require.NoError(t, err)
		cutoff, err := Cutoff(db)
		require.NoError(t, err)
		require.Equal(t, want, cutoff)
		requireOnlyAbove(t, db, cutoff)
		c.requireReadable(t, db, cutoff, c.tip())
	}
	p.opts.Interval = 0 // no background passes in this test
	advance := func(n int) {
		for range n {
			require.NoError(t, p.Committed(c.commit(t)))
		}
	}

	advance(40)
	prune(15) // snapshots at 15 and 30 are in progress
	p.SnapshotDone(30)
	prune(15)
	p.SnapshotDone(15)
	release, err := p.Pin(20)
	require.NoError(t, err)
	again, err := p.Pin(20)
	require.NoError(t, err)
	prune(20)
	release()
	release() // releasing twice must not drop the other pin
	prune(20)
	again()
	prune(38)

	_, err = p.Pin(37)
	require.ErrorIs(t, err, flat.ErrPruned)
	release, err = p.Pin(38)
	require.NoError(t, err)
	release()

	// The cutoff never falls, even with a longer window after a restart.
	p = newPruner(t, db, custom(30, 10), 0)
	prune(38)
}

// stopAfter is a context that is cancelled after n checks, which stops a pass
// between two batches.
type stopAfter struct {
	context.Context
	n int
}

func (s *stopAfter) Err() error {
	if s.n--; s.n < 0 {
		return context.Canceled
	}
	return nil
}

func TestResumeAfterCrash(t *testing.T) {
	resumed := false
	for batches := range 12 {
		for _, flushed := range []bool{false, true} {
			fs := vfs.NewStrictMem()
			db := openDB(t, fs)
			c := newChain(db, int64(batches))
			for range 30 {
				c.commit(t)
			}
			p := newPruner(t, db, custom(4, 10), 0)
			_, err := p.Prune(&stopAfter{context.Background(), batches}, c.tip())
			require.ErrorIs(t, err, context.Canceled)
			if flushed { // some deletions reached disk
				require.NoError(t, db.Flush())
			}

			// Power loss: everything that was not synced is gone.
			fs.SetIgnoreSyncs(true)
			require.NoError(t, db.Close())
			fs.ResetToSyncedState()
			fs.SetIgnoreSyncs(false)

			db = openDB(t, fs)
			require.NotEmpty(t, dump(t, db, flat.NSLive))
			cutoff, err := Cutoff(db)
			require.NoError(t, err)
			require.Equal(t, int64(26), cutoff, "the cutoff must precede deletions")
			requireCommitInfo(t, db, cutoff, c.tip())
			c.requireReadable(t, db, cutoff, c.tip())
			left := len(dump(t, db, flat.NSChanged))

			p = newPruner(t, db, custom(4, 10), 0)
			deleted, err := p.Prune(context.Background(), c.tip())
			require.NoError(t, err)
			requireOnlyAbove(t, db, cutoff)
			c.requireReadable(t, db, cutoff, c.tip())
			require.Equal(t, left-deleted, len(dump(t, db, flat.NSChanged)))
			resumed = resumed || (flushed && batches > 0 && deleted > 0)
			require.NoError(t, db.Close())
		}
	}
	require.True(t, resumed, "no case resumed a half-finished pass")
}

// requireCommitInfo checks that exactly the heights from oldest to tip have
// commit info.
func requireCommitInfo(t testing.TB, r pebble.Reader, oldest, tip int64) {
	t.Helper()
	want := map[string]string{}
	for height := oldest; height <= tip; height++ {
		want[string(history.CommitInfoKey(height))] = "info"
	}
	got := dump(t, r, flat.NSMeta)
	delete(got, string(cutoffKey))
	delete(got, string(history.LatestKey()))
	require.Equal(t, want, got)
}

// A kill before the cutoff reaches disk must lose the commit info deletions
// with it.
func TestCrashBeforeCutoffIsDurable(t *testing.T) {
	fs := vfs.NewStrictMem()
	db := openDB(t, fs)
	c := newChain(db, 2)
	for range 30 {
		c.commit(t)
	}
	fs.SetIgnoreSyncs(true)
	_, err := newPruner(t, db, custom(4, 10), 0).Prune(context.Background(), c.tip())
	require.NoError(t, err)
	require.NoError(t, db.Close())
	fs.ResetToSyncedState()
	fs.SetIgnoreSyncs(false)

	db = openDB(t, fs)
	defer db.Close()
	cutoff, err := Cutoff(db)
	require.NoError(t, err)
	require.Zero(t, cutoff)
	requireCommitInfo(t, db, 1, c.tip())
	c.requireReadable(t, db, 0, c.tip())
}

// Blocks are committed while background passes run and while readers hold
// database snapshots older than the cutoff.
func TestBackgroundPassWithOpenReaders(t *testing.T) {
	db := openDB(t, vfs.NewMem())
	c := newChain(db, 7)
	p := newPruner(t, db, pruningtypes.NewPruningOptions(pruningtypes.PruningEverything), 0)
	type reader struct {
		snap     *pebble.Snapshot
		from, to int64
	}
	var readers []reader
	for height := int64(1); height <= 200; height++ {
		require.NoError(t, p.Committed(c.commit(t)))
		if height%25 == 3 {
			snap := db.NewSnapshot()
			cutoff, err := Cutoff(snap)
			require.NoError(t, err)
			readers = append(readers, reader{snap, cutoff, height})
		}
	}
	require.Eventually(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return !p.running
	}, 30*time.Second, time.Millisecond)
	cutoff, err := Cutoff(db)
	require.NoError(t, err)
	require.Equal(t, int64(198), cutoff)
	requireOnlyAbove(t, db, cutoff)
	c.requireReadable(t, db, cutoff, c.tip())
	for _, r := range readers {
		require.Less(t, r.to, cutoff)
		c.requireReadable(t, r.snap, r.from, r.to)
		require.NoError(t, r.snap.Close())
	}
	p.Close()
	require.NoError(t, db.Close())
}

// Backfill may write a height that the cutoff has just passed, in the middle of
// a deletion batch. The next pass must find those records.
func TestRecordsWrittenDuringPassAreFoundLater(t *testing.T) {
	db := openDB(t, vfs.NewMem())
	defer db.Close()
	put := func(height int64, key string) {
		batch := db.NewBatch()
		defer batch.Close()
		require.NoError(t, batch.Set(flat.HistoryKey("evm", []byte(key), height), []byte{0}, nil))
		require.NoError(t, batch.Set(flat.ChangedKey(height, "evm", []byte(key)), nil, nil))
		require.NoError(t, batch.Commit(pebble.Sync))
	}
	put(1, "a")
	put(9, "a")
	p := newPruner(t, db, custom(0, 10), 0)
	p.beforeBatchCommit = func() { put(5, "late") }
	_, err := p.Prune(context.Background(), 10)
	require.NoError(t, err)
	requireOnlyAbove(t, db, 0)
	p.beforeBatchCommit = nil
	_, err = p.Prune(context.Background(), 10)
	require.NoError(t, err)
	require.Empty(t, dump(t, db, flat.NSHistory))
	require.Empty(t, dump(t, db, flat.NSChanged))
}

func TestCommitInfoIsDeletedWithItsHeight(t *testing.T) {
	db := openDB(t, vfs.NewMem())
	defer db.Close()
	c := newChain(db, 5)
	p := newPruner(t, db, custom(3, 10), 0)
	for range 300 { // heights beyond one byte
		c.commit(t)
	}
	_, err := p.Prune(context.Background(), c.tip())
	require.NoError(t, err)
	requireCommitInfo(t, db, 297, 300)
	latest, closer, err := db.Get(history.LatestKey())
	require.NoError(t, err)
	require.Equal(t, "latest", string(latest))
	require.NoError(t, closer.Close())
}

func TestCorruptRecordsStopPruning(t *testing.T) {
	db := openDB(t, vfs.NewMem())
	defer db.Close()
	c := newChain(db, 3)
	for range 20 {
		c.commit(t)
	}
	bad := append(binary.BigEndian.AppendUint64([]byte{flat.NSChanged}, 5), "bank"...)
	require.NoError(t, db.Set(bad, nil, pebble.Sync))
	p := newPruner(t, db, custom(2, 10), 0)
	_, err := p.Prune(context.Background(), c.tip())
	require.ErrorIs(t, err, flat.ErrCorrupt)
	require.ErrorIs(t, p.Committed(c.commit(t)), flat.ErrCorrupt)
	c.requireReadable(t, db, 18, c.tip())

	require.NoError(t, db.Set(cutoffKey, bytes.Repeat([]byte{0xff}, 8), pebble.Sync))
	_, err = New(db, custom(2, 10), 0)
	require.ErrorIs(t, err, flat.ErrCorrupt)
}

// TestCatchingUpKeepsResting prunes a long old backlog while few blocks commit,
// as after a history backfill. Its rests must stay whole however many blocks
// commit before it ends.
func TestCatchingUpKeepsResting(t *testing.T) {
	c := newChain(openDB(t, vfs.NewMem()), 1)
	for range 500 {
		c.commit(t)
	}
	tip := c.tip()
	p := newPruner(t, c.db, custom(10, 1_000_000), 0)
	p.fullSpeedLag = 20
	require.NoError(t, p.Committed(tip))
	pace := &pacer{p: p, seen: tip, warnAt: math.MaxInt64}
	var batches, deleted, committed int64
	shortest := time.Hour
	_, err := p.prune(context.Background(), tip, func(heights int64, _ time.Duration) time.Duration {
		deleted += heights
		if batches++; batches%10 == 0 {
			committed++
			require.NoError(t, p.Committed(tip+committed))
		}
		shortest = min(shortest, pace.rest(heights, time.Second))
		return 0
	})
	require.NoError(t, err)
	require.Greater(t, committed, p.fullSpeedLag, "the pass was too short")
	require.InDelta(t, tip-10, deleted, 5, "heights reported by the pass")
	require.Greater(t, shortest, 3*time.Second)
}

// TestRestEndsWhenBacklogGrows gives a batch that took an hour a rest of four,
// then commits many blocks during it.
func TestRestEndsWhenBacklogGrows(t *testing.T) {
	c := newChain(openDB(t, vfs.NewMem()), 1)
	defer c.db.Close()
	for range 50 {
		c.commit(t)
	}
	tip := c.tip()
	p := newPruner(t, c.db, custom(10, 1_000_000), 0)
	p.batchBytes = defaultBatchBytes // one batch
	require.NoError(t, p.Committed(tip))
	pace := &pacer{p: p, seen: tip, warnAt: math.MaxInt64}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	calls := 0
	_, err := p.prune(ctx, tip, func(heights int64, _ time.Duration) time.Duration {
		if calls++; calls == 2 {
			require.NoError(t, p.Committed(tip+2*p.fullSpeedLag))
		}
		return pace.rest(heights, time.Hour)
	})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
}

// TestBacklogBoundInSimulatedTime deletes a height per millisecond of work while
// blocks commit at half that rate, which is 2.5 times faster than a fully
// resting pass can follow.
func TestBacklogBoundInSimulatedTime(t *testing.T) {
	const backlog, blockTime = 5_000, 2 * time.Millisecond
	p := newPruner(t, openDB(t, vfs.NewMem()), custom(10, 1_000_000), 0)
	pace := &pacer{p: p, seen: backlog, warnAt: math.MaxInt64}
	var now time.Duration
	for deleted := int64(1); deleted <= 200_000; deleted++ {
		now += time.Millisecond
		tip := backlog + int64(now/blockTime)
		require.NoError(t, p.Committed(tip))
		now += pace.rest(1, time.Millisecond)
		require.LessOrEqual(t, tip-deleted, int64(backlog+defaultFullSpeedLag))
	}
}

// TestReportsFallingBehind keeps a background pass busy while blocks commit. It
// must report the backlog at twice the full-speed lag, then each time that
// doubles, and Committed must never wait for it.
func TestReportsFallingBehind(t *testing.T) {
	c := newChain(openDB(t, vfs.NewMem()), 1)
	defer c.db.Close()
	for range 40 {
		c.commit(t)
	}
	p := newPruner(t, c.db, custom(5, 10), 0)
	p.fullSpeedLag = 10
	var out bytes.Buffer // the pass writes to it; read it after Close
	p.SetLogger(log.NewTMLogger(log.NewSyncWriter(&out)))
	tip := c.tip()
	ready, next := make(chan struct{}), make(chan struct{})
	p.beforeBatchCommit = func() {
		select {
		case ready <- struct{}{}:
			<-next
		case <-next: // The test has released the remaining batches.
		}
	}
	require.NoError(t, p.Committed(tip))
	// Each batch deletes at most a few heights while 30 commit.
	for range 5 {
		<-ready // Let the pruner sample the previous tip before advancing it.
		for range 30 {
			tip++
			require.NoError(t, p.Committed(tip))
		}
		next <- struct{}{}
	}
	close(next)
	p.Close()
	require.Contains(t, out.String(), "heights_behind")
	reports := strings.Count(out.String(), "heights_behind")
	require.GreaterOrEqual(t, reports, 2)
	require.LessOrEqual(t, reports, 3, "reports must get rarer:\n%s", out.String())
}

func waitIdle(t *testing.T, p *Pruner) {
	t.Helper()
	require.Eventually(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return !p.running
	}, 30*time.Second, time.Millisecond)
}

// Each pass falls eight heights further behind than the one before. No pass
// reaches the reporting limit of 20 by itself, but together they do.
func TestBacklogCountsAcrossPasses(t *testing.T) {
	c := newChain(openDB(t, vfs.NewMem()), 1)
	defer c.db.Close()
	for range 320 {
		c.commit(t)
	}
	p := newPruner(t, c.db, custom(5, 1), 0)
	p.batchBytes = defaultBatchBytes // one batch per pass
	p.fullSpeedLag = 10
	var out bytes.Buffer
	p.SetLogger(log.NewTMLogger(log.NewSyncWriter(&out)))
	tip, blocks, passes := int64(40), 10, 0
	p.beforeBatchCommit = func() {
		if passes++; passes > 7 {
			return
		}
		for range blocks {
			tip++
			_ = p.Committed(tip)
		}
		blocks += 8
	}
	require.NoError(t, p.Committed(tip))
	waitIdle(t, p)
	require.GreaterOrEqual(t, passes, 7)
	require.Contains(t, out.String(), "heights_behind")
}

// A rest asks again every 50 ms. The heights of its batch count only once, or
// the backlog would seem to shrink while the pass sleeps.
func TestRestCountsHeightsOnce(t *testing.T) {
	c := newChain(openDB(t, vfs.NewMem()), 1)
	defer c.db.Close()
	for range 50 {
		c.commit(t)
	}
	p := newPruner(t, c.db, custom(10, 1_000_000), 0)
	p.batchBytes = defaultBatchBytes
	calls, total := 0, int64(0)
	_, err := p.prune(context.Background(), c.tip(), func(heights int64, _ time.Duration) time.Duration {
		calls++
		total += heights
		return 150 * time.Millisecond
	})
	require.NoError(t, err)
	require.Greater(t, calls, 1)
	require.LessOrEqual(t, total, int64(40))
}

func TestComparisonPinSurvivesRestart(t *testing.T) {
	fs := vfs.NewMem()
	db := openDB(t, fs)
	c := newChain(db, 1)
	for range 8 {
		c.commit(t)
	}
	require.NoError(t, HoldComparison(db, 3))
	require.NoError(t, db.Close())
	db = openDB(t, fs)
	defer db.Close()
	p := newPruner(t, db, custom(2, 10), 0)
	pass := func() int64 {
		t.Helper()
		_, err := p.Prune(t.Context(), c.tip())
		require.NoError(t, err)
		cutoff, err := Cutoff(db)
		require.NoError(t, err)
		return cutoff
	}
	require.EqualValues(t, 3, pass())
	c.requireReadable(t, db, 3, c.tip())
	hash := []byte("root")
	ok, err := ComparisonPassed(db, 3, hash)
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, FinishComparison(db, 3, hash, map[string]int64{"bank": 2, "empty": 0}))
	ok, err = ComparisonPassed(db, 3, hash)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = ComparisonPassed(db, 3, []byte("other"))
	require.NoError(t, err)
	require.False(t, ok)
	require.Greater(t, pass(), int64(3))
	require.NoError(t, db.Set(comparisonKey, []byte{1}, pebble.Sync))
	_, err = p.Prune(t.Context(), c.tip())
	require.ErrorIs(t, err, flat.ErrCorrupt)
}

func TestComparisonIncompleteIsNotAPass(t *testing.T) {
	fs := vfs.NewMem()
	db := openDB(t, fs)
	require.NoError(t, HoldComparison(db, 3))
	require.NoError(t, RecordIncomplete(db, 3, flat.ErrCorrupt))
	require.NoError(t, db.Close())
	db = openDB(t, fs)
	defer db.Close()
	pending, err := PendingComparison(db)
	require.NoError(t, err)
	require.Zero(t, pending)
	passed, err := ComparisonPassed(db, 3, []byte("root"))
	require.NoError(t, err)
	require.False(t, passed)
	raw, closer, err := db.Get(incompleteKey)
	require.NoError(t, err)
	require.Contains(t, string(raw), "height 3")
	require.NoError(t, closer.Close())
}

func TestComparisonClearsProgress(t *testing.T) {
	db, err := pebble.Open(t.TempDir(), nil)
	require.NoError(t, err)
	defer db.Close()
	key := flat.MetaKey("switch/audit-cursor")
	for _, action := range []string{"replace", "pass", "incomplete"} {
		t.Run(action, func(t *testing.T) {
			require.NoError(t, HoldComparison(db, 3))
			require.NoError(t, db.Set(key, []byte("saved"), pebble.NoSync))
			switch action {
			case "replace":
				require.NoError(t, HoldComparison(db, 3))
			case "pass":
				require.NoError(t, FinishComparison(db, 3, []byte("hash"), map[string]int64{"bank": 1}))
			case "incomplete":
				require.NoError(t, RecordIncomplete(db, 3, errors.New("missing")))
			}
			_, closer, err := db.Get(key)
			if closer != nil {
				require.NoError(t, closer.Close())
			}
			require.ErrorIs(t, err, pebble.ErrNotFound)
		})
	}
}
