//go:build pebbledb

package capture

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"strconv"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

type countedSource struct {
	dbm.DB
	reads *int64
}

func (s countedSource) Get(key []byte) ([]byte, error) { *s.reads++; return s.DB.Get(key) }

// BenchmarkBlockCheck compares one block of 55 changed keys, the mean of the
// mainnet window in f8's estimate, on a tree of COMPARE_KEYS records. The source
// was just written, so its nodes are in memory. A cold disk is slower.
func BenchmarkBlockCheck(b *testing.B) {
	records := 200_000
	if s := os.Getenv("COMPARE_KEYS"); s != "" {
		var err error
		records, err = strconv.Atoi(s)
		require.NoError(b, err)
	}
	source, err := dbm.NewDB("application", dbm.PebbleDBBackend, b.TempDir())
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, source.Close()) })
	record := func(n int) []byte {
		sum := sha256.Sum256(binary.BigEndian.AppendUint64(nil, uint64(n)))
		return sum[:]
	}
	filler := newSmallApp(b, source, nil, switchStores...)
	for n := 0; n < records; {
		writeBlock(filler, func(i int, store types.KVStore, _ int64) {
			for ; i == 0 && n < records; n++ {
				store.Set(record(n), record(n))
				if (n+1)%50_000 == 0 {
					n++
					return
				}
			}
		})
	}
	f := follow(b, source, keepAll, func(*journal.Entry) {})
	var reads int64
	c, err := NewBlockCheck(countedSource{source, &reads}, f.db, nil)
	require.NoError(b, err)
	require.NoError(b, c.Start(f.LastBlockHeight()))

	next := records
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		writeBlock(f.smallApp, func(s int, store types.KVStore, h int64) {
			for k := 0; s == 0 && k < 55; k++ {
				switch old := record((i*7919 + k*3571) % records); {
				case k < 5:
					store.Set(record(next), old)
					next++
				case k < 10:
					store.Delete(old)
				default:
					store.Set(old, binary.BigEndian.AppendUint64(old, uint64(h)))
				}
			}
		})
		tip := f.catchUp(b)
		b.StartTimer()
		require.NoError(b, c.Advance(b.Context(), tip))
	}
	b.ReportMetric(float64(reads)/float64(b.N), "reads/op")
}
