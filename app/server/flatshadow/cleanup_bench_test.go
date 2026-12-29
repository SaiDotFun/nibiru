//go:build pebbledb

package flatshadow

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlprune"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Run with -benchtime=1x. Each case uses the same source layout and disk.
func BenchmarkCleanupCommits(b *testing.B) {
	for _, job := range []string{"idle", "below", "step"} {
		for _, engine := range []dbm.BackendType{dbm.GoLevelDBBackend, dbm.PebbleDBBackend} {
			b.Run(job+"/"+string(engine), func(b *testing.B) {
				for range b.N {
					cleanupCommits(b, job, engine)
				}
			})
		}
	}
}

func cleanupCommits(b *testing.B, job string, engine dbm.BackendType) {
	dir := b.TempDir()
	src, err := dbm.NewDB("application", engine, dir)
	require.NoError(b, err)
	defer src.Close()
	// Four roots and a commit info per height. Step must find a new
	// boundary repeatedly, with a long retained range above it.
	const expired = 200_000
	const tip = expired + 362_880
	for start := 1; start <= tip; start += 1000 {
		batch := src.NewBatch()
		for h := start; h < min(start+1000, tip+1); h++ {
			if err := batch.Set(fmt.Appendf(nil, "s/%d", h), []byte{1}); err != nil {
				b.Fatal(err)
			}
			for _, prefix := range []string{"s/k:bank/r", "s/k:auth/r", "s/k:evm/r", "s/k:wasm/r"} {
				if err := batch.Set(binary.BigEndian.AppendUint64([]byte(prefix), uint64(h)), []byte{1}); err != nil {
					b.Fatal(err)
				}
			}
		}
		require.NoError(b, batch.Write())
		require.NoError(b, batch.Close())
	}
	require.NoError(b, src.Compact([]byte{0}, []byte{255}))
	db, err := pebble.Open(filepath.Join(dir, "flat.db"), nil)
	require.NoError(b, err)
	defer db.Close()
	rng := rand.New(rand.NewSource(1))
	done := make(chan error, 1)
	start := time.Now()
	var elapsed time.Duration
	if job != "idle" {
		r := iavlprune.Releaser{DB: src}
		go func() {
			var err error
			if job == "below" {
				err = r.Below(b.Context(), expired+1)
			} else {
				var expiry iavlprune.Expiry
				var finished bool
				for !finished && err == nil {
					finished, err = expiry.Step(b.Context(), r, expired+1)
				}
			}
			elapsed = time.Since(start)
			done <- err
		}()
	}
	var samples [100]time.Duration
	for i := range samples {
		tick := time.Now()
		samples[i] = cleanupBlock(b, db, rng, tip+1+int64(i))
		time.Sleep(4*time.Millisecond - time.Since(tick))
	}
	window := time.Since(start)
	slices.Sort(samples[:])
	b.ReportMetric(float64(samples[49].Microseconds()), "p50-us")
	b.ReportMetric(float64(samples[98].Microseconds()), "p99-us")
	b.ReportMetric(float64(samples[99].Microseconds()), "max-us")
	if job != "idle" {
		require.NoError(b, <-done)
		require.Greater(b, elapsed, window)
		b.ReportMetric(5*expired/elapsed.Seconds(), "keys/s")
	}
}

// Same block shape as BenchmarkCommitDuringCatchUp.
func cleanupBlock(b *testing.B, db *pebble.DB, rng *rand.Rand, h int64) time.Duration {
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
	err := batch.Commit(pebble.Sync)
	elapsed := time.Since(start)
	require.NoError(b, err)
	return elapsed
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
