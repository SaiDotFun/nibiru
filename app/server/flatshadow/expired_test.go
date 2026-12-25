//go:build pebbledb

package flatshadow

import (
	"encoding/binary"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlprune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
)

func TestExpireKeepsRepairSource(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			previous := engine
			engine = backend
			t.Cleanup(func() { engine = previous })
			n := newNode(t)
			n.blocks(8)
			last := n.app.LastCommitID()
			require.NoError(t, n.db.Close())
			old := openOldDB(t, n.dir)
			raw := openRaw(t, t.TempDir())
			c := cleanup{source: old, raw: raw, logger: log.NewNopLogger(), store: &router.Store{},
				last: last.Version, hash: last.Hash, releaser: iavlprune.Releaser{DB: old},
				snapshots: new(atomic.Pointer[snapshotGate])}
			c.snapshots.Store(newSnapshotGate(nil))
			require.NoError(t, raw.Set(flat.MetaKey("prune/cutoff"), binary.BigEndian.AppendUint64(nil, 9), pebble.Sync))
			require.NoError(t, prune.HoldComparison(raw, last.Version))
			check := func(want int64) {
				t.Helper()
				require.NoError(t, c.release(t.Context(), 8))
				got, err := iavlprune.OldestRoot(old)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
			check(1)
			require.NoError(t, prune.FinishComparison(raw, last.Version, last.Hash, map[string]int64{"bank": 1}))
			check(8)
			source, err := openSource(old, c.logger)
			require.NoError(t, err)
			require.Equal(t, last, source.last)
			require.NoError(t, old.Close())
			n.switchDirect()
		})
	}
}
