//go:build pebbledb

package convert

import (
	"bytes"
	"flag"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/iavl"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var activation = flag.Int("activation", 2_000, "delegations to move in TestActivation")

// TestActivation times what an upgrade block does: read every record of the
// old store, write it to the contract's store, commit, and then check each
// record against the old store once more.
//
//	go test -tags pebbledb -run TestActivation -v ./wasm-contracts/x-staking-json/convert -activation 1000000
func TestActivation(t *testing.T) {
	open := func() types.CommitKVStore {
		db, err := dbm.NewDB("store", dbm.PebbleDBBackend, t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })
		store, err := iavl.LoadStore(db, log.NewNopLogger(), types.NewKVStoreKey("s"), types.CommitID{}, false, 500_000, false)
		require.NoError(t, err)
		return store
	}
	source := open()
	keys, values := delegationStore(*activation)
	for i := range keys {
		source.Set(keys[i], values[i])
	}
	source.Commit()
	keys, values = nil, nil

	copyRecord := func(key, value []byte) ([]byte, []byte, error) { return key, value, nil }
	for _, design := range []struct {
		name string
		move func(key, value []byte) ([]byte, []byte, error)
	}{{"copy", copyRecord}, {"JSON", ToJSON}} {
		target := open()
		var size, count int
		each := func(visit func(key, value []byte)) time.Duration {
			start := time.Now()
			iterator := source.Iterator(nil, nil)
			defer iterator.Close()
			for ; iterator.Valid(); iterator.Next() {
				key, value, err := design.move(iterator.Key(), iterator.Value())
				require.NoError(t, err)
				visit(key, value)
			}
			return time.Since(start)
		}
		read := each(func(key, value []byte) {
			size += len(key) + len(value)
			count++
		})
		write := each(target.Set)
		start := time.Now()
		target.Commit()
		commit := time.Since(start)
		check := each(func(key, value []byte) {
			if !bytes.Equal(target.Get(key), value) {
				t.Fatalf("record %x differs", key)
			}
		})
		require.Equal(t, *activation, count)
		t.Logf("%s: %d records, %d bytes each. Read and convert %.1fs. With writes %.1fs, commit %.1fs, check %.1fs.",
			design.name, count, size/count, read.Seconds(), write.Seconds(), commit.Seconds(), check.Seconds())
	}
}
