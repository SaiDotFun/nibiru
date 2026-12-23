package prune_test

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// BenchmarkMainnetLoad commits blocks shaped like a 3,000-block mainnet sample
// through the flat CommitMultiStore: 55 changes per block, 21 of them among 410
// slashing keys and the rest among 200,000 others. A pass runs every 1,000
// blocks and keeps 1,000. Blocks follow each other without a pause, so passes
// overlap far more commits than they would on a chain. It runs without pruning
// before and after, to show how much the machine's load moves the timings. From
// the first pass that deletes on, "due" covers the 500 blocks after a pass is
// due and "later" the 500 after those.
func BenchmarkMainnetLoad(b *testing.B) {
	const (
		blocks       = 6_000
		hotKeys      = 410
		hotWrites    = 21
		otherKeys    = 200_000
		otherWrites  = 34
		passInterval = 1_000
	)
	off := pruningtypes.NewPruningOptions(pruningtypes.PruningNothing)
	on := pruningtypes.NewCustomPruningOptions(1_000, passInterval)
	for _, run := range []struct {
		name string
		opts pruningtypes.PruningOptions
	}{{"pruning=off", off}, {"pruning=on", on}, {"pruning=off-again", off}} {
		b.Run(run.name, func(b *testing.B) {
			db, err := pebble.Open(b.TempDir(), &pebble.Options{Logger: quietLogger{}})
			require.NoError(b, err)
			defer db.Close()
			s := multi.NewStore(db, log.NewNopLogger())
			defer s.Close()
			s.SetPruning(run.opts)
			slashing, evm := types.NewKVStoreKey("slashing"), types.NewKVStoreKey("evm")
			s.MountStoreWithDB(slashing, types.StoreTypeIAVL, nil)
			s.MountStoreWithDB(evm, types.StoreTypeIAVL, nil)
			require.NoError(b, s.LoadLatestVersion())

			rng := rand.New(rand.NewSource(1))
			write := func(store types.StoreKey, id int) {
				key, value := make([]byte, 40), make([]byte, 100)
				binary.BigEndian.PutUint64(key, uint64(id)*0x9E3779B97F4A7C15) // spread the keys
				rng.Read(value)
				s.GetCommitKVStore(store).Set(key, value)
			}
			for id := range hotKeys {
				write(slashing, id)
			}
			for id := range otherKeys {
				write(evm, id)
			}
			s.Commit()

			mib := func() float64 { return float64(db.Metrics().DiskSpaceUsage()) / (1 << 20) }
			for b.Loop() {
				commits := make([]time.Duration, 0, blocks)
				for n := 1; n <= blocks; n++ {
					for range hotWrites {
						write(slashing, rng.Intn(hotKeys))
					}
					for range otherWrites {
						write(evm, rng.Intn(otherKeys))
					}
					s.WorkingHash()
					start := time.Now()
					s.Commit()
					commits = append(commits, time.Since(start))
					if n%passInterval == 0 {
						cutoff, err := prune.Cutoff(db)
						require.NoError(b, err)
						b.Logf("block %d: %.1f MiB, cutoff %d", n, mib(), cutoff)
					}
				}
				report := func(name string, times []time.Duration) {
					slices.Sort(times)
					for _, q := range []int{50, 95, 99} {
						b.ReportMetric(float64(times[len(times)*q/100].Microseconds()), fmt.Sprintf("%s-p%d-µs", name, q))
					}
				}
				var due, later []time.Duration
				for i := 2 * passInterval; i < blocks; i += passInterval {
					due = append(due, commits[i:i+passInterval/2]...)
					later = append(later, commits[i+passInterval/2:i+passInterval]...)
				}
				report("due", due)
				report("later", later)
				report("all", commits)
				b.ReportMetric(float64(commits[blocks-1].Microseconds()), "max-µs")
				b.ReportMetric(mib(), "MiB")
			}
		})
	}
}

type quietLogger struct{}

func (quietLogger) Infof(string, ...any)           {}
func (quietLogger) Fatalf(format string, a ...any) { panic(format) }
