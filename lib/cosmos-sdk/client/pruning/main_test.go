package pruning

import (
	"io"
	"testing"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

type storeOnlyApp struct {
	servertypes.Application
	cms storetypes.CommitMultiStore
}

func (a storeOnlyApp) CommitMultiStore() storetypes.CommitMultiStore { return a.cms }

// plainStore hides PruneStores; pruningStore exposes it. Neither is a
// *rootmulti.Store.
type plainStore struct{ storetypes.CommitMultiStore }

type pruningStore struct {
	storetypes.CommitMultiStore
	storetypes.HeightPruner
}

// runPrune commits five heights, runs `prune custom --pruning-keep-recent 2`
// on them, and returns the command's error.
func runPrune(
	t *testing.T, wrap func(*rootmulti.Store) storetypes.CommitMultiStore,
) error {
	t.Helper()
	cmd := Cmd(func(
		logger log.Logger, db dbm.DB, _ io.Writer, _ servertypes.AppOptions,
	) servertypes.Application {
		t.Cleanup(func() { _ = db.Close() })
		store := rootmulti.NewStore(db, logger)
		key := storetypes.NewKVStoreKey("main")
		store.MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
		require.NoError(t, store.LoadLatestVersion())
		for height := byte(1); height <= 5; height++ {
			store.GetCommitKVStore(key).Set([]byte("k"), []byte{height})
			store.Commit()
		}
		return storeOnlyApp{cms: wrap(store)}
	}, t.TempDir())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"custom", "--pruning-keep-recent", "2", "--app-db-backend", "goleveldb",
	})
	return cmd.Execute()
}

func TestPruneThroughInterface(t *testing.T) {
	var cms storetypes.CommitMultiStore
	err := runPrune(t, func(s *rootmulti.Store) storetypes.CommitMultiStore {
		cms = pruningStore{s, s}
		return cms
	})
	require.NoError(t, err)
	for height := int64(1); height <= 5; height++ {
		_, err := cms.CacheMultiStoreWithVersion(height)
		if height < 3 {
			require.Error(t, err, "height %d should be pruned", height)
		} else {
			require.NoError(t, err, "height %d should be kept", height)
		}
	}
}

func TestPruneRejectsStoreWithoutPruner(t *testing.T) {
	err := runPrune(t, func(s *rootmulti.Store) storetypes.CommitMultiStore {
		return plainStore{s}
	})
	require.ErrorContains(t, err, "does not support pruning")
}
