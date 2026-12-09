package rootmulti

import (
	"fmt"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// WorkingHash must equal the hash the next Commit returns, for writes to
// IAVL, transient, and memory stores, and it must not commit anything.
func TestWorkingHashMatchesCommit(t *testing.T) {
	store := NewStore(dbm.NewMemDB(), log.NewNopLogger())
	iavl1 := types.NewKVStoreKey("iavl1")
	iavl2 := types.NewKVStoreKey("iavl2")
	trans := types.NewTransientStoreKey("trans")
	mem := types.NewMemoryStoreKey("mem")
	store.MountStoreWithDB(iavl1, types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(iavl2, types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(trans, types.StoreTypeTransient, nil)
	store.MountStoreWithDB(mem, types.StoreTypeMemory, nil)
	require.NoError(t, store.LoadLatestVersion())

	for block := 1; block <= 3; block++ {
		k := []byte(fmt.Sprintf("key-%d", block))
		store.GetCommitKVStore(iavl1).Set(k, []byte("one"))
		if block != 2 { // a block that leaves iavl2 unchanged
			store.GetCommitKVStore(iavl2).Set(k, []byte("two"))
		}
		store.GetCommitKVStore(trans).Set(k, []byte("transient"))
		store.GetCommitKVStore(mem).Set(k, []byte("memory"))

		working := store.WorkingHash()
		require.Equal(t, working, store.WorkingHash(), "block %d: stable", block)
		require.Equal(t, int64(block-1), store.LastCommitID().Version, "block %d: nothing committed", block)

		commit := store.Commit()
		require.Equal(t, int64(block), commit.Version)
		require.Equal(t, commit.Hash, working, "block %d", block)
	}

	// After a commit with no new writes, the working hash is the last hash.
	require.Equal(t, store.LastCommitID().Hash, store.WorkingHash())
}
