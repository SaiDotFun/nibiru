package iavl

import (
	"strings"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cosmos/iavl"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

func TestImmutableScanAcrossCommit(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.MemDBBackend, dbm.GoLevelDBBackend, dbm.PebbleDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			db, err := dbm.NewDB("scan", backend, t.TempDir())
			if err != nil && backend == dbm.PebbleDBBackend && strings.HasPrefix(err.Error(), "unknown db_backend") {
				t.Skip(err)
			}
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()
			raw, err := LoadStoreWithPrefix(db, []byte("s/k:wasm/"), nil, types.NewKVStoreKey("wasm"), types.CommitID{}, false, 0, 0, false)
			require.NoError(t, err)
			store := raw.(*Store)
			// Exceed MemDB's 64-entry iterator buffer.
			for i := range 128 {
				store.Set([]byte{byte(i)}, []byte{byte(i)})
			}
			view, err := store.GetImmutable(store.Commit().Version)
			require.NoError(t, err)
			it := view.Iterator(nil, nil)

			store.Delete([]byte{99})
			done := make(chan struct{})
			go func() {
				defer close(done)
				store.Commit()
			}()
			defer func() {
				require.NoError(t, it.Close())
				<-done
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("paused immutable iterator blocked commit")
			}
			if backend != dbm.MemDBBackend {
				require.IsType(t, (*iavl.FastIterator)(nil), it)
			}
			require.Nil(t, store.Get([]byte{99}))
			require.Equal(t, []byte{99}, view.Get([]byte{99}))
			for i := range 128 {
				require.True(t, it.Valid())
				require.Equal(t, []byte{byte(i)}, it.Value())
				it.Next()
			}
			require.False(t, it.Valid())
			require.NoError(t, it.Error())
		})
	}
}
