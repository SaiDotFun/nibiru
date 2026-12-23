package journal_test

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// Replaying the journal of the full app into an empty store must give the same
// app hash at every height. That fails if any module writes to a persistent
// store by a path that the capture does not see.
func TestCaptureSeesEveryAppWrite(t *testing.T) {
	chain, _ := testapp.NewNibiruTestApp(app.GenesisState{})
	source := chain.CommitMultiStore().(*rootmulti.Store)
	j, err := journal.Open(t.TempDir()+"/journal", nil)
	require.NoError(t, err)
	defer j.Close()

	target := rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger())
	var keys []types.StoreKey
	for _, key := range source.StoreKeysByName() {
		if source.GetCommitKVStore(key).GetStoreType() == types.StoreTypeIAVL {
			keys = append(keys, key)
			target.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
		}
	}
	require.NotEmpty(t, keys)
	require.NoError(t, target.LoadLatestVersion())
	chain.SetStreamingService(journal.NewCapture(j, log.NewNopLogger(), keys))

	var parent []byte
	replayer := journal.NewReplayer(j, target, keys, types.CommitID{})
	start := time.Now().UTC()
	server := chain.ABCIServer()
	for h := int64(1); h <= 20; h++ {
		hash := binary.BigEndian.AppendUint64(make([]byte, 24), uint64(h))
		// Hour-long blocks make the epoch hooks, and so mint, write too.
		at := start.Add(time.Duration(h) * time.Hour)
		res, err := server.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{
			Height: h, Time: at, Hash: hash,
			Header: &tmproto.Header{
				Height: h, Time: at, AppHash: chain.LastCommitID().Hash,
				LastBlockId: tmproto.BlockID{Hash: parent},
			},
		})
		require.NoError(t, err)
		_, err = server.Commit(t.Context(), &abci.RequestCommit{})
		require.NoError(t, err)
		parent = hash

		got, err := replayer.CatchUp(context.Background())
		require.NoError(t, err)
		require.Equal(t, h, got)
		require.Equal(t, res.AppHash, target.LastCommitID().Hash, "height %d", h)
	}
}
