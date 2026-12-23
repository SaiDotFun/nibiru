package prune

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// Block shape: 1,000 overwrites of 128-byte values among 200,000 keys of 40
// bytes.
const (
	benchKeys    = 200_000
	benchChanges = 1_000
)

type benchChain struct {
	db     *pebble.DB
	rng    *rand.Rand
	height int64
}

func newBenchChain(b *testing.B) *benchChain {
	db, err := pebble.Open(b.TempDir(), &pebble.Options{FS: vfs.Default, Logger: quiet{}})
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, db.Close()) })
	return &benchChain{db: db, rng: rand.New(rand.NewSource(1))}
}

func (c *benchChain) commit(b *testing.B, sync *pebble.WriteOptions) time.Duration {
	c.height++
	batch := c.db.NewBatch()
	defer batch.Close()
	key, value, prior := make([]byte, 40), make([]byte, 128), make([]byte, 129)
	prior[0] = 1
	picked := make(map[int]struct{}, benchChanges)
	for len(picked) < benchChanges {
		n := c.rng.Intn(benchKeys)
		if _, dup := picked[n]; dup {
			continue
		}
		picked[n] = struct{}{}
		// Spread keys over the key space, as hashed EVM slots are.
		binary.BigEndian.PutUint64(key, uint64(n)*0x9E3779B97F4A7C15)
		c.rng.Read(value)
		c.rng.Read(prior[1:])
		require.NoError(b, batch.Set(flat.LiveKey("evm", key), value, nil))
		require.NoError(b, batch.Set(flat.HistoryKey("evm", key, c.height), prior, nil))
		require.NoError(b, batch.Set(flat.ChangedKey(c.height, "evm", key), nil, nil))
	}
	start := time.Now()
	require.NoError(b, batch.Commit(sync))
	return time.Since(start)
}

// BenchmarkDeleteRate writes 1,000 blocks, then prunes all but 10 in one pass.
// The write rate counts changes, each of which writes three records.
func BenchmarkDeleteRate(b *testing.B) {
	for b.Loop() {
		c := newBenchChain(b)
		var writing time.Duration
		for range 1_000 {
			writing += c.commit(b, pebble.Sync)
		}
		p, err := New(c.db, custom(10, 10), 0)
		require.NoError(b, err)
		before := bytesWritten(b, c.db)
		start := time.Now()
		deleted, err := p.Prune(context.Background(), c.height)
		require.NoError(b, err)
		pruning := time.Since(start)
		p.Close()
		b.ReportMetric(float64(before)/float64(c.height*benchChanges), "B/written")
		b.ReportMetric(float64(bytesWritten(b, c.db)-before)/float64(deleted), "B/deleted")
		b.ReportMetric(float64(c.height*benchChanges)/writing.Seconds(), "written/s")
		b.ReportMetric(float64(deleted)/pruning.Seconds(), "deleted/s")
	}
}

// BenchmarkSteadyState commits 1,500 blocks back to back while a 300-block
// window is pruned in the background. It reports how many expired blocks were
// still on disk at worst and the final database size.
func BenchmarkSteadyState(b *testing.B) {
	for b.Loop() {
		c := newBenchChain(b)
		p, err := New(c.db, custom(300, 100), 0)
		require.NoError(b, err)
		var lag int64
		for range 1_500 {
			c.commit(b, pebble.Sync)
			require.NoError(b, p.Committed(c.height))
			if c.height > 400 && c.height%100 == 99 {
				lag = max(lag, c.height-300-oldestLeft(b, c.db))
			}
		}
		p.Close()
		b.ReportMetric(float64(lag), "max-lag-blocks")
		b.ReportMetric(float64(c.db.Metrics().DiskSpaceUsage())/(1<<20), "MiB")
	}
}

// BenchmarkCommitDuringCatchUp starts with 1,000 expired blocks and commits a
// block every 25 ms, with and without a pass deleting the backlog.
func BenchmarkCommitDuringCatchUp(b *testing.B) {
	for _, pruning := range []bool{false, true} {
		b.Run(fmt.Sprintf("pruning=%t", pruning), func(b *testing.B) {
			for b.Loop() {
				c := newBenchChain(b)
				for range 1_000 {
					c.commit(b, pebble.NoSync)
				}
				p, err := New(c.db, custom(0, 10), 0)
				require.NoError(b, err)
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan int, 1)
				if pruning {
					go func(tip int64) {
						deleted, _ := p.Prune(ctx, tip)
						done <- deleted
					}(c.height)
				} else {
					done <- 0
				}
				var commits []time.Duration
				for range 300 {
					start := time.Now()
					commits = append(commits, c.commit(b, pebble.Sync))
					time.Sleep(25*time.Millisecond - time.Since(start))
				}
				cancel()
				b.ReportMetric(float64(<-done), "deleted")
				p.Close()
				slices.Sort(commits)
				b.ReportMetric(float64(commits[len(commits)/2].Microseconds()), "p50-µs")
				b.ReportMetric(float64(commits[len(commits)*99/100].Microseconds()), "p99-µs")
			}
		})
	}
}

// bytesWritten waits for compactions and returns all bytes written so far to
// the log and to tables. Unlike the timings, it does not depend on load.
func bytesWritten(b *testing.B, db *pebble.DB) uint64 {
	require.NoError(b, db.Flush())
	require.Eventually(b, func() bool {
		return db.Metrics().Compact.NumInProgress == 0
	}, time.Minute, 50*time.Millisecond)
	total := db.Metrics().Total()
	return total.BytesIn + total.BytesFlushed + total.BytesCompacted
}

// oldestLeft is the lowest height in the changed-key list.
func oldestLeft(b *testing.B, db *pebble.DB) int64 {
	iter, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{flat.NSChanged}, UpperBound: []byte{flat.NSChanged + 1},
	})
	require.NoError(b, err)
	defer iter.Close()
	require.True(b, iter.First())
	return int64(binary.BigEndian.Uint64(iter.Key()[1:9]))
}
