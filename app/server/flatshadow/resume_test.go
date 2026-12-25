//go:build pebbledb

package flatshadow_test

import (
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/statesync"
	"github.com/NibiruChain/nibiru/v2/bft/statesync/mocks"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Stop after the last chunk, before consensus has saved its bootstrap state.
// Only the application database survives. No peer can offer a second snapshot.
func TestResumeAfterRestore(t *testing.T) {
	for _, backend := range []string{"iavl", "flat"} {
		t.Run(backend, func(t *testing.T) {
			logger := log.NewNopLogger()
			key := storetypes.NewKVStoreKey("bank")
			open := func(dir string) (*baseapp.BaseApp, func()) {
				t.Helper()
				db, err := dbm.NewPebbleDB(backend, dir)
				require.NoError(t, err)
				app := baseapp.NewBaseApp("resume", logger, db, nil)
				var flat *multi.Store
				if backend == "flat" {
					flat = multi.NewStore(db.DB(), logger)
					app.SetCMS(flat)
				}
				app.MountStores(key)
				// A fresh snapshot directory cannot supply a stale receipt.
				snaps, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
				require.NoError(t, err)
				app.SetSnapshot(snaps, snapshottypes.NewSnapshotOptions(0, 2))
				require.NoError(t, app.LoadLatestVersion())
				return app, func() {
					if flat != nil {
						require.NoError(t, flat.Close())
					}
					require.NoError(t, db.Close())
				}
			}

			source, closeSource := open(t.TempDir())
			stamp := time.Unix(1800000000, 0).UTC()
			cms := source.CommitMultiStore()
			cms.GetKVStore(key).Set([]byte("a"), []byte("value"))
			cms.SetCommitHeader(tmproto.Header{Height: 1, Time: stamp})
			want := cms.Commit()
			snap, err := source.SnapshotManager().Create(1)
			require.NoError(t, err)
			wire, err := snap.ToABCI()
			require.NoError(t, err)

			dir := t.TempDir()
			target, closeTarget := open(dir)
			offer := target.OfferSnapshot(abci.RequestOfferSnapshot{Snapshot: &wire, AppHash: want.Hash})
			require.Equal(t, abci.ResponseOfferSnapshot_ACCEPT, offer.Result)
			observe := flatshadow.SnapshotHeader(target.CommitMultiStore())
			require.NotNil(t, observe)
			observe(1, want.Hash, stamp)
			for i := range snap.Chunks {
				chunk, err := source.SnapshotManager().LoadChunk(snap.Height, snap.Format, i)
				require.NoError(t, err)
				applied := target.ApplySnapshotChunk(abci.RequestApplySnapshotChunk{Index: i, Chunk: chunk})
				require.Equal(t, abci.ResponseApplySnapshotChunk_ACCEPT, applied.Result)
			}
			require.Equal(t, want, target.LastCommitID())
			closeTarget()
			closeSource()

			app, closeApp := open(dir)
			defer closeApp()
			require.Equal(t, want, app.LastCommitID())
			client, err := proxy.NewLocalClientCreator(app.ABCIServer()).NewABCIClient()
			require.NoError(t, err)
			require.NoError(t, client.Start())
			defer func() { require.NoError(t, client.Stop()) }()
			metrics := proxy.NopMetrics()
			r := statesync.NewReactor(*cmtcfg.DefaultStateSyncConfig(),
				proxy.NewAppConnSnapshot(client, metrics), proxy.NewAppConnQuery(client, metrics), statesync.NopMetrics())
			r.SetSwitch(p2p.NewSwitch(cmtcfg.TestP2PConfig(), nil))
			resume := func(hash []byte) (sm.State, *cmttypes.Commit, error) {
				headers := &mocks.StateProvider{}
				state := sm.State{LastBlockHeight: 1, LastBlockTime: stamp, AppHash: hash}
				headers.On("AppHash", mock.Anything, uint64(1)).Return(hash, nil)
				headers.On("State", mock.Anything, uint64(1)).Return(state, nil)
				headers.On("Commit", mock.Anything, uint64(1)).Return(&cmttypes.Commit{Height: 1}, nil)
				state, commit, err := r.Sync(headers, 0)
				headers.AssertCalled(t, "State", mock.Anything, uint64(1))
				return state, commit, err
			}
			_, _, err = resume([]byte("wrong"))
			require.Error(t, err)
			state, commit, err := resume(want.Hash)
			require.NoError(t, err)
			require.Equal(t, want.Hash, state.AppHash)
			require.Equal(t, want.Version, state.LastBlockHeight)
			require.Equal(t, want.Version, commit.Height)
			require.Equal(t, []byte("value"), app.CommitMultiStore().GetKVStore(key).Get([]byte("a")))
		})
	}
}
