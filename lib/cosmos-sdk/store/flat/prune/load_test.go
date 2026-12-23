package prune_test

import (
	"encoding/binary"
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
// overlap far more commits than they would on a chain.
func BenchmarkMainnetLoad(b *testing.B) {
	const (
		blocks       = 6_000
		hotKeys      = 410
		hotWrites    = 21
		otherKeys    = 200_000
		otherWrites  = 34
		passInterval = 1_000
	)
	for name, opts := range map[string]pruningtypes.PruningOptions{
		"pruning=off": pruningtypes.NewPruningOptions(pruningtypes.PruningNothing),
		"pruning=on":  pruningtypes.NewCustomPruningOptions(1_000, passInterval),
	} {
		b.Run(name, func(b *testing.B) {
			db, err := pebble.Open(b.TempDir(), &pebble.Options{Logger: quietLogger{}})
			require.NoError(b, err)
			defer db.Close()
			s := multi.NewStore(db, log.NewNopLogger())
			defer s.Close()
			s.SetPruning(opts)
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
				slices.Sort(commits)
				b.ReportMetric(float64(commits[blocks/2].Microseconds()), "p50-µs")
				b.ReportMetric(float64(commits[blocks*99/100].Microseconds()), "p99-µs")
				b.ReportMetric(float64(commits[blocks-1].Microseconds()), "max-µs")
				b.ReportMetric(mib(), "MiB")
				require.NoError(b, db.Compact([]byte{0}, []byte{0xff}, false))
				b.ReportMetric(mib(), "MiB-compacted")
			}
		})
	}
}

type quietLogger struct{}

func (quietLogger) Infof(string, ...any)           {}
func (quietLogger) Fatalf(format string, a ...any) { panic(format) }
