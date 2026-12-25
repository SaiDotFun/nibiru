//go:build pebbledb

package flatshadow

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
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
				last: last.Version, hash: last.Hash, releaser: iavlprune.Releaser{DB: old}}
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
			c.worker = newHistoryWorker(n.dir)
			// The first span cannot start. Only expired heights below the
			// durable index boundary can go while waiting for space.
			require.NoError(t, raw.Set(backfill.OldestKey(), binary.BigEndian.AppendUint64(nil, 8), pebble.Sync))
			require.NoError(t, raw.Set(flat.MetaKey("prune/cutoff"), binary.BigEndian.AppendUint64(nil, 5), pebble.Sync))
			d := newDisk(t, historyReserve)
			// Even a persistent deletion error must let the index start
			// when it has space. The next poll retries the same roots.
			failed := errors.New("delete failed")
			c.releaser.BeforeWrite = func() error { return failed }
			for range 2 {
				require.NoError(t, c.waitForHistorySpace(t.Context(), n.dir, time.Millisecond))
				require.ErrorIs(t, c.err, failed)
			}
			d.free.Store(historyReserve - 1)
			c.releaser.BeforeWrite = func() error {
				d.free.Store(512 << 20) // simulate space returned before the next poll
				return nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, c.waitForHistorySpace(ctx, n.dir, time.Millisecond))
			got, err := iavlprune.OldestRoot(old)
			require.NoError(t, err)
			require.EqualValues(t, 5, got)
			require.NoError(t, raw.Set(flat.MetaKey("prune/cutoff"), binary.BigEndian.AppendUint64(nil, 9), pebble.Sync))
			check(8)
			require.NoError(t, prune.FinishComparison(raw, last.Version, last.Hash, map[string]int64{"bank": 1}))
			source, err := openSource(old, c.logger)
			require.NoError(t, err)
			require.Equal(t, last, source.last)
			require.NoError(t, old.Close())
			// The legacy chooser still checks its separate staging budget.
			d.free.Store(freeToImport)
			switched, switchErr := choose(n.dir, n.height+1)
			require.NoError(t, switchErr)
			require.True(t, switched)
		})
	}
}
