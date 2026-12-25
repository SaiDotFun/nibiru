//go:build pebbledb

package multi

import (
	"encoding/binary"
	"math/rand"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// BenchmarkBlock reads and overwrites 1,000 random records of 200,000 and
// commits, on Pebble with synced commits. Both stores keep all history.
func BenchmarkBlock(b *testing.B) {
	const records, writes = 200_000, 1_000
	stores := map[string]func(*dbm.PebbleDB) types.CommitMultiStore{
		"flat": func(db *dbm.PebbleDB) types.CommitMultiStore { return NewStore(db.DB(), log.NewNopLogger()) },
		"iavl": func(db *dbm.PebbleDB) types.CommitMultiStore { return rootmulti.NewStore(db, log.NewNopLogger()) },
	}
	for name, open := range stores {
		b.Run(name, func(b *testing.B) {
			db, err := dbm.NewPebbleDB("application", b.TempDir())
			require.NoError(b, err)
			defer db.Close()
			s := open(db)
			if s, ok := s.(*Store); ok {
				defer s.Close()
			}
			key := types.NewKVStoreKey("bank")
			s.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
			require.NoError(b, s.LoadLatestVersion())

			rng := rand.New(rand.NewSource(1))
			write := func(id int) {
				value := make([]byte, 100)
				rng.Read(value)
				record := make([]byte, 32)
				binary.BigEndian.PutUint64(record, uint64(id)*0x9E3779B97F4A7C15) // spread the keys
				store := s.GetCommitKVStore(key)
				store.Get(record)
				store.Set(record, value)
			}
			for id := range records {
				write(id)
			}
			s.Commit()
			before := db.DB().Metrics().WAL.BytesIn
			b.ResetTimer()
			for range b.N {
				for range writes {
					write(rng.Intn(records))
				}
				s.WorkingHash()
				s.Commit()
			}
			b.StopTimer()
			after := db.DB().Metrics().WAL.BytesIn
			b.ReportMetric(float64(after-before)/float64(b.N), "wal-B/block")
		})
	}
}
