//go:build pebbledb

package dbconvert

import (
	"encoding/binary"
	"math/rand"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

// BenchmarkStage copies and verifies 2 million records of 250 bytes, half of
// each value random. Run with -benchtime=1x.
func BenchmarkStage(b *testing.B) {
	const n, valueSize = 2_000_000, 218
	src := database{name: "bench.db", path: filepath.Join(b.TempDir(), "bench.db")}
	db, err := leveldb.OpenFile(src.path, nil)
	require.NoError(b, err)
	rng := rand.New(rand.NewSource(1))
	batch := new(leveldb.Batch)
	key, value := make([]byte, 32), make([]byte, valueSize)
	for i := range n {
		rng.Read(key)
		binary.BigEndian.PutUint32(key[28:], uint32(i))
		rng.Read(value[:valueSize/2])
		batch.Put(key, value)
		if batch.Len() == 10_000 {
			require.NoError(b, db.Write(batch, nil))
			batch.Reset()
		}
	}
	require.NoError(b, db.Close())
	defer func(old uint64) { tableSize = old }(tableSize)
	tableSize = 64 << 20

	level, err := openSource(src.path)
	require.NoError(b, err)
	defer level.Close()
	b.SetBytes(n * (32 + valueSize))
	b.ResetTimer()
	for range b.N {
		records, _, err := stage(src, level, log.NewNopLogger())
		require.NoError(b, err)
		require.EqualValues(b, n, records)
		b.StopTimer()
		_, from, err := fingerprint(src.path)
		require.NoError(b, err)
		_, to, err := fingerprint(src.staging())
		require.NoError(b, err)
		b.ReportMetric(float64(to)/float64(from), "size-ratio")
	}
}
