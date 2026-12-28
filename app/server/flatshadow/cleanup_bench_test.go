//go:build pebbledb

package flatshadow

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlprune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Run with -benchtime=1x. Compare Below with restFactor set to zero in
// iavlprune for a second build. Step drains one batch at a time.
// Keep both databases on the same filesystem.
func BenchmarkCleanupCommits(b *testing.B) {
	for _, job := range []string{"idle", "flat", "below", "step", "remove", "natural", "above"} {
		for _, engine := range []dbm.BackendType{dbm.GoLevelDBBackend, dbm.PebbleDBBackend} {
			name := job
			if job != "idle" && job != "flat" {
				name += "/" + string(engine)
			}
			b.Run(name, func(b *testing.B) {
				for range b.N {
					cleanupCommits(b, job, engine)
				}
			})
			if job == "idle" || job == "flat" {
				break
			}
		}
	}
}

func cleanupCommits(b *testing.B, job string, engine dbm.BackendType) {
	dir := b.TempDir()
	path := filepath.Join(dir, "flat.db")
	db, err := pebble.Open(path, nil)
	require.NoError(b, err)
	defer db.Close()
	rng := rand.New(rand.NewSource(1))
	const tip = 1000
	for h := int64(1); h <= tip; h++ {
		cleanupBlock(b, db, rng, h, pebble.NoSync)
	}
	require.NoError(b, db.Flush())
	require.NoError(b, db.Compact([]byte{0}, []byte{255}, true))
	var run func() error
	var compact func() error
	var deleted int
	switch job {
	case "flat":
		deleted = 2 * 1000 * tip
		p, err := prune.New(db, pruningtypes.NewCustomPruningOptions(0, 10), 0)
		require.NoError(b, err)
		defer p.Close()
		run = func() error {
			if err := p.Committed(tip); err != nil {
				return err
			}
			for until := time.Now().Add(2 * time.Minute); time.Now().Before(until); {
				it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte{flat.NSChanged}, UpperBound: []byte{flat.NSChanged + 1}})
				if err != nil {
					return err
				}
				finished := false
				if it.First() {
					finished = binary.BigEndian.Uint64(it.Key()[1:]) > tip
				}
				if err := it.Close(); err != nil {
					return err
				}
				if finished {
					return nil
				}
				if err := p.Committed(tip + 1); err != nil {
					return err
				}
				time.Sleep(10 * time.Millisecond)
			}
			return fmt.Errorf("flat pruning timed out")
		}
		compact = func() error { return db.Compact([]byte{0}, []byte{255}, true) }
	case "below", "step", "remove", "natural", "above":
		src, err := dbm.NewDB("application", engine, dir)
		require.NoError(b, err)
		path = filepath.Join(dir, "application.db")
		if job == "above" {
			// One new tree has 511 nodes. The limiter charges each node once.
			store := rootmulti.NewStore(src, log.NewNopLogger())
			key := types.NewKVStoreKey("bank")
			store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
			require.NoError(b, store.LoadLatestVersion())
			store.Commit()
			for i := range 256 {
				store.GetKVStore(key).Set(binary.BigEndian.AppendUint64(nil, uint64(i)), []byte{1})
			}
			store.Commit()
			deleted = 512
			run = func() error {
				return (iavlprune.Releaser{DB: src, Limiter: rate.NewLimiter(historyRate, 100)}).Above(b.Context(), 1, 2, 2)
			}
		} else {
			// Below only needs the orphan lifetime, node hash and a retained root.
			const nodes = 800000
			seedExpired(b, src, nodes)
			deleted = 2*nodes + 2
			r := iavlprune.Releaser{DB: src}
			run = func() error {
				if job != "step" {
					return r.Below(b.Context(), 2)
				}
				var expiry iavlprune.Expiry
				for {
					done, err := expiry.Step(b.Context(), r, 2)
					if err != nil || done {
						return err
					}
				}
			}
		}
		compact = func() error { return src.Compact([]byte{0}, []byte{255}) }
		require.NoError(b, compact())
		if job == "remove" || job == "natural" {
			require.NoError(b, src.Close())
			// Stress per-entry unlink costs even on a fast local SSD.
			if job == "remove" {
				for i := range 120000 {
					require.NoError(b, os.WriteFile(filepath.Join(path, fmt.Sprint(i)), []byte{1}, 0600))
				}
			}
			require.NoError(b, markReleased(db, path))
			path = filepath.Join(dir, releasedName)
			require.NoError(b, os.Rename(filepath.Join(dir, "application.db"), path))
			deleted++ // retained root
			run = func() error {
				gone, err := removeReleased(db, dir)
				if err == nil && !gone {
					return fmt.Errorf("directory remains")
				}
				return err
			}
			compact = nil
		} else {
			defer src.Close()
		}
	}
	// Pebble removes obsolete files asynchronously after setup compaction.
	// Give it time to finish before sampling free space.
	time.Sleep(2 * time.Second)
	measureCleanup(b, dir, path, job, run, compact, deleted, func(i int) time.Duration { return cleanupBlock(b, db, rng, tip+1+int64(i), pebble.Sync) })
}

// Sample free space after deletion and again after explicit compaction.
// Other writers on the same volume also affect the free space readings.
func measureCleanup(b *testing.B, dir, path, job string, run, compact func() error, deleted int, commit func(int) time.Duration) {
	size := func() int64 {
		entries, err := os.ReadDir(path)
		require.NoError(b, err)
		var total int64
		for _, e := range entries {
			info, err := e.Info()
			if os.IsNotExist(err) {
				continue
			}
			require.NoError(b, err)
			total += info.Size()
		}
		return total
	}
	before := size()
	free := func() int64 {
		usage, err := vfs.Default.GetDiskUsage(dir)
		require.NoError(b, err)
		return int64(usage.AvailBytes)
	}
	initial := free()
	b.ReportMetric(float64(before)/(1<<20), "MiB")
	var commits []time.Duration
	start := time.Now()
	// Record an upper bound on time to 32 MiB of net free space.
	// An absent metric means the threshold was never observed.
	reached := false
	sample := func() {
		if !reached && free()-initial >= 32<<20 {
			reached = true
			b.ReportMetric(time.Since(start).Seconds(), "first32-s")
		}
	}
	done := make(chan error, 1)
	var elapsed time.Duration
	if run != nil {
		go func() {
			err := run()
			elapsed = time.Since(start)
			done <- err
		}()
	}
	for i := range 100 {
		tick := time.Now()
		commits = append(commits, commit(i))
		sample()
		time.Sleep(4*time.Millisecond - time.Since(tick))
	}
	window := time.Since(start)
	b.ReportMetric(window.Seconds(), "window-s")
	slices.Sort(commits)
	for name, i := range map[string]int{"p50-us": 49, "p99-us": 98, "max-us": 99} {
		b.ReportMetric(float64(commits[i].Microseconds()), name)
	}
	if run == nil {
		return
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
wait:
	for {
		select {
		case err := <-done:
			require.NoError(b, err)
			sample()
			break wait
		case <-ticker.C:
			sample()
		}
	}
	if job != "natural" && job != "above" && elapsed < window {
		b.Errorf("%s ended after %s before the %s sample finished", job, elapsed, window)
	}
	b.ReportMetric(elapsed.Seconds(), "delete-s")
	b.ReportMetric(float64(free()-initial)/(1<<20), "net-MiB")
	b.ReportMetric(float64(deleted)/elapsed.Seconds(), "keys/s")
	if compact != nil {
		b.ReportMetric(float64(size())/(1<<20), "end-MiB")
		if job != "above" {
			time.Sleep(time.Second)
			sample()
			b.ReportMetric(float64(free()-initial)/(1<<20), "wait-MiB")
		}
		require.NoError(b, compact())
		b.ReportMetric(float64(size())/(1<<20), "compact-MiB")
	}
	if job != "above" {
		for until := time.Now().Add(2 * time.Second); !reached && time.Now().Before(until); {
			sample()
			time.Sleep(10 * time.Millisecond)
		}
		b.ReportMetric(float64(free()-initial)/(1<<20), "freed-MiB")
	}
	b.ReportMetric(time.Since(start).Seconds(), "probe-s")
}

// Same block shape as BenchmarkCommitDuringCatchUp.
func cleanupBlock(b *testing.B, db *pebble.DB, rng *rand.Rand, h int64, opts *pebble.WriteOptions) time.Duration {
	batch := db.NewBatch()
	defer batch.Close()
	var key [40]byte
	var val [128]byte
	var prior [129]byte
	prior[0] = 1
	seen := make(map[int]bool, 1000)
	for len(seen) < 1000 {
		n := rng.Intn(200000)
		if seen[n] {
			continue
		}
		seen[n] = true
		binary.BigEndian.PutUint64(key[:], uint64(n)*0x9E3779B97F4A7C15)
		rng.Read(val[:])
		rng.Read(prior[1:])
		if err := batch.Set(flat.LiveKey("evm", key[:]), val[:], nil); err != nil {
			b.Fatal(err)
		}
		if err := batch.Set(flat.HistoryKey("evm", key[:], h), prior[:], nil); err != nil {
			b.Fatal(err)
		}
		if err := batch.Set(flat.ChangedKey(h, "evm", key[:]), nil, nil); err != nil {
			b.Fatal(err)
		}
	}
	start := time.Now()
	err := batch.Commit(opts)
	elapsed := time.Since(start)
	require.NoError(b, err)
	return elapsed
}

func seedExpired(b *testing.B, src dbm.DB, n int) {
	require.NoError(b, src.Set([]byte("s/1"), []byte{1}))
	for _, h := range []uint64{1, 2} {
		require.NoError(b, src.Set(binary.BigEndian.AppendUint64([]byte("s/k:bank/r"), h), []byte{1}))
	}
	p := binary.BigEndian.AppendUint64([]byte("s/k:bank/o"), 1)
	p = binary.BigEndian.AppendUint64(p, 1)
	rng := rand.New(rand.NewSource(2))
	var val [256]byte
	for i := 0; i < n; i += 1000 {
		batch := src.NewBatch()
		for j := range 1000 {
			hash := make([]byte, 32)
			binary.BigEndian.PutUint64(hash, uint64(i+j))
			rng.Read(hash[8:])
			rng.Read(val[:])
			if err := batch.Set(append([]byte("s/k:bank/n"), hash...), val[:]); err != nil {
				b.Fatal(err)
			}
			if err := batch.Set(append(p, hash...), []byte{1}); err != nil {
				b.Fatal(err)
			}
		}
		require.NoError(b, batch.Write())
		require.NoError(b, batch.Close())
	}
}

// Even one expired height can have more orphans than fit in a batch.
func TestCleanupTakesTurnsWithBackfill(t *testing.T) {
	src := dbm.NewMemDB()
	defer src.Close()
	store := rootmulti.NewStore(src, log.NewNopLogger())
	key := types.NewKVStoreKey("bank")
	store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	store.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	require.NoError(t, store.LoadLatestVersion())
	const last = 140
	for h := 1; h <= last; h++ {
		if h <= 2 {
			for i := range 3000 {
				store.GetKVStore(key).Set(binary.BigEndian.AppendUint64(nil, uint64(i)), []byte{byte(h)})
			}
		}
		store.GetKVStore(key).Set([]byte("balance"), []byte{byte(h)})
		store.Commit()
	}
	raw := openRaw(t, t.TempDir())
	require.NoError(t, raw.Set(backfill.OldestKey(), binary.BigEndian.AppendUint64(nil, last), pebble.Sync))
	require.NoError(t, raw.Set(flat.MetaKey("prune/cutoff"), binary.BigEndian.AppendUint64(nil, 2), pebble.Sync))
	writes := 0
	c := cleanup{worker: &historyWorker{}, store: &router.Store{}, raw: raw, writable: true, last: last, logger: log.NewNopLogger(),
		releaser: iavlprune.Releaser{DB: src, BeforeWrite: func() error { writes++; return nil }}}
	turn := func(oldest int64) {
		writes = 0
		require.NoError(t, c.expire(t.Context(), oldest))
		require.LessOrEqual(t, writes, 1)
	}
	turn(last)
	require.Equal(t, 1, writes)
	require.Less(t, c.cutoff, int64(2))
	publications := 0
	err := backfill.Run(t.Context(), backfill.Config{Source: src, Dest: raw, VerifyBeforePublish: true, OnPublish: func(p backfill.Progress) {
		publications++
		turn(p.Oldest)
		require.Equal(t, 1, writes)
	}})
	require.NoError(t, err)
	require.Greater(t, publications, 1)
	oldest, _, err := backfill.Oldest(raw)
	require.NoError(t, err)
	require.EqualValues(t, 2, oldest)
	for i := 0; i < 30 && c.cutoff < 2; i++ {
		turn(oldest)
	}
	require.EqualValues(t, 2, c.cutoff)
	require.NoError(t, backfill.VerifyRange(t.Context(), raw, src, nil, 2, last))
}
