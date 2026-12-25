package baseapp_test

import (
	"encoding/binary"
	"math/rand"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// TestCloseDuringSnapshot stops an app right after the commit that starts a
// snapshot, closes its database, and starts it again.
func TestCloseDuringSnapshot(t *testing.T) {
	home, snapshotDir := t.TempDir(), t.TempDir()
	metadata := dbm.NewMemDB()
	key := sdk.NewKVStoreKey("state")
	start := func() (*baseapp.BaseApp, dbm.DB) {
		db, err := dbm.NewGoLevelDB("application", home)
		require.NoError(t, err)
		store, err := snapshots.NewStore(metadata, snapshotDir)
		require.NoError(t, err)
		app := baseapp.NewBaseApp("close", log.TestingLogger(), db, nil,
			baseapp.SetSnapshot(store, snapshottypes.NewSnapshotOptions(1, 2)))
		app.MountStores(key)
		app.SetInitChainer(func(ctx sdk.Context, _ abci.RequestInitChain) abci.ResponseInitChain {
			r := rand.New(rand.NewSource(1))
			for i := uint64(0); i < 50_000; i++ {
				value := make([]byte, 100)
				_, _ = r.Read(value)
				ctx.KVStore(key).Set(binary.BigEndian.AppendUint64(nil, i), value)
			}
			return abci.ResponseInitChain{}
		})
		require.NoError(t, app.LoadLatestVersion())
		return app, db
	}
	commit := func(app *baseapp.BaseApp, height int64) {
		app.BeginBlock(sdk.RequestBeginBlock{Header: tmproto.Header{Height: height}})
		app.EndBlock(sdk.RequestEndBlock{Height: height})
		app.Commit()
	}

	app, db := start()
	app.InitChain(abci.RequestInitChain{})
	commit(app, 1)
	require.NoError(t, app.Close())
	require.NoError(t, db.Close())

	app, db = start()
	require.EqualValues(t, 1, app.LastBlockHeight())
	// The snapshot either finished before Close or is not there at all.
	for _, snapshot := range app.ListSnapshots(abci.RequestListSnapshots{}).Snapshots {
		for i := uint32(0); i < snapshot.Chunks; i++ {
			require.NotEmpty(t, app.LoadSnapshotChunk(abci.RequestLoadSnapshotChunk{
				Height: snapshot.Height, Format: snapshot.Format, Chunk: i,
			}).Chunk)
		}
	}
	commit(app, 2)
	require.NoError(t, app.Close())
	require.NoError(t, db.Close())
}

func TestCloseWithoutSnapshots(t *testing.T) {
	require.NoError(t, baseapp.NewBaseApp("close", log.NewNopLogger(), dbm.NewMemDB(), nil).Close())
}
