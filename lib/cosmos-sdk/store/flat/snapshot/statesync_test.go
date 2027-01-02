package snapshot_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/statesync"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// flatStore gives BaseApp a CommitMultiStore whose snapshots and last commit
// come from flat records.
type flatStore struct {
	storetypes.CommitMultiStore
	node snapshot.TestNode
}

var _ snapshottypes.VerifiedSnapshotter = flatStore{}

func (s flatStore) LastCommitID() storetypes.CommitID         { return s.node.LastCommitID() }
func (s flatStore) Snapshot(h uint64, w protoio.Writer) error { return s.node.Snapshot(h, w) }
func (s flatStore) PruneSnapshotHeight(int64)                 {}
func (s flatStore) SetSnapshotInterval(uint64)                {}
func (s flatStore) SnapshotFormat() uint32                    { return s.node.SnapshotFormat() }
func (s flatStore) FinishRestore() error                      { return s.node.FinishRestore() }
func (s flatStore) Restore(h uint64, f uint32, r protoio.Reader) (snapshottypes.SnapshotItem, error) {
	return s.node.Restore(h, f, r)
}

func (s flatStore) RestoreVerified(
	h uint64, appHash []byte, dir string, r protoio.Reader,
) (snapshottypes.SnapshotItem, error) {
	return s.node.RestoreVerified(h, appHash, dir, r)
}

// newApp returns an app on n. A height above zero commits state there and
// takes its snapshot.
func newApp(t *testing.T, n snapshot.TestNode, height int64, value string) *baseapp.BaseApp {
	db := dbm.NewMemDB()
	app := baseapp.NewBaseApp(t.Name(), log.NewNopLogger(), db, nil)
	app.SetCMS(flatStore{CommitMultiStore: store.NewCommitMultiStore(db), node: n})
	snapshotStore, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
	require.NoError(t, err)
	app.SetSnapshot(snapshotStore, snapshottypes.NewSnapshotOptions(1, 2))
	require.NoError(t, app.LoadLatestVersion())
	if height > 0 {
		n.Commit(t, height, []string{"bank"}, func(_ string, set func(k, v []byte)) {
			set([]byte("key"), []byte(value))
		})
		_, err := app.SnapshotManager().Create(uint64(height))
		require.NoError(t, err)
	}
	return app
}

// newPeer returns a state sync reactor for newApp.
func newPeer(t *testing.T, n snapshot.TestNode, height int64, value string) *statesync.Reactor {
	app := newApp(t, n, height, value)
	client, err := proxy.NewLocalClientCreator(app.ABCIServer()).NewABCIClient()
	require.NoError(t, err)
	require.NoError(t, client.Start())
	t.Cleanup(func() { _ = client.Stop() })
	metrics := proxy.NopMetrics()
	return statesync.NewReactor(*cmtcfg.DefaultStateSyncConfig(),
		proxy.NewAppConnSnapshot(client, metrics), proxy.NewAppConnQuery(client, metrics),
		statesync.NopMetrics())
}

// headers stands for the light client: it knows the chain's true app hashes.
type headers map[uint64][]byte

func (h headers) AppHash(_ context.Context, height uint64) ([]byte, error) {
	return h[height], nil
}

func (h headers) Commit(_ context.Context, height uint64) (*cmttypes.Commit, error) {
	return &cmttypes.Commit{Height: int64(height)}, nil
}

func (h headers) State(_ context.Context, height uint64) (sm.State, error) {
	return sm.State{LastBlockHeight: int64(height), AppHash: h[height]}, nil
}

// TestStateSyncTriesAnotherSnapshot joins a network of two peers. The syncer
// takes the newest snapshot first, and that peer's state is not the chain's.
func TestStateSyncTriesAnotherSnapshot(t *testing.T) {
	joining, forged, honest := snapshot.OpenNode(t, t.TempDir()),
		snapshot.OpenNode(t, t.TempDir()), snapshot.OpenNode(t, t.TempDir())
	reactors := []*statesync.Reactor{
		newPeer(t, joining, 0, ""),
		newPeer(t, forged, 8, "forged"),
		newPeer(t, honest, 7, "honest"),
	}
	switches := p2p.MakeConnectedSwitches(cmtcfg.TestP2PConfig(), len(reactors),
		func(i int, sw *p2p.Switch) *p2p.Switch {
			sw.AddReactor("STATESYNC", reactors[i])
			return sw
		}, p2p.Connect2Switches)
	t.Cleanup(func() {
		for _, sw := range switches {
			_ = sw.Stop()
		}
	})

	chain := headers{7: honest.AppHash(), 8: bytes.Repeat([]byte{8}, 32)}
	type result struct {
		state sm.State
		err   error
	}
	done := make(chan result, 1)
	go func() {
		state, _, err := reactors[0].Sync(chain, 5*time.Second)
		done <- result{state, err}
	}()
	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.EqualValues(t, 7, got.state.LastBlockHeight)
	case <-time.After(45 * time.Second):
		t.Fatal("state sync did not finish")
	}
	require.EqualValues(t, 7, joining.LastCommitID().Version)
	require.Equal(t, honest.AppHash(), joining.AppHash())
}

// An unfinished restore has loaded its height, but it must take another offer.
// A finished one must keep its state.
func TestOfferAfterUnfinishedRestore(t *testing.T) {
	source, target := snapshot.OpenNode(t, t.TempDir()), snapshot.OpenNode(t, t.TempDir())
	peer, app := newApp(t, source, 7, "value"), newApp(t, target, 0, "")
	good := peer.ListSnapshots(abci.RequestListSnapshots{}).Snapshots[0]
	require.EqualValues(t, 1, good.Chunks)
	chunk := peer.LoadSnapshotChunk(abci.RequestLoadSnapshotChunk{
		Height: good.Height, Format: good.Format,
	}).Chunk
	offer := func(s *abci.Snapshot) abci.ResponseOfferSnapshot_Result {
		return app.OfferSnapshot(abci.RequestOfferSnapshot{Snapshot: s, AppHash: source.AppHash()}).Result
	}
	apply := func(index uint32) abci.ResponseApplySnapshotChunk_Result {
		return app.ApplySnapshotChunk(abci.RequestApplySnapshotChunk{Index: index, Chunk: chunk}).Result
	}

	// The extra chunk fails the restore after its records are installed.
	decoded, err := snapshottypes.SnapshotFromABCI(good)
	require.NoError(t, err)
	decoded.Chunks++
	decoded.Metadata.ChunkHashes = append(decoded.Metadata.ChunkHashes, decoded.Metadata.ChunkHashes[0])
	extra, err := decoded.ToABCI()
	require.NoError(t, err)
	require.Equal(t, abci.ResponseOfferSnapshot_ACCEPT, offer(&extra))
	require.Equal(t, abci.ResponseApplySnapshotChunk_ACCEPT, apply(0))
	require.Equal(t, abci.ResponseApplySnapshotChunk_REJECT_SNAPSHOT, apply(1))
	require.EqualValues(t, 7, app.LastBlockHeight())
	require.Zero(t, app.Info(abci.RequestInfo{}).LastBlockHeight)

	require.Equal(t, abci.ResponseOfferSnapshot_ACCEPT, offer(good))
	require.Equal(t, abci.ResponseApplySnapshotChunk_ACCEPT, apply(0))
	require.Equal(t, abci.ResponseOfferSnapshot_ABORT, offer(good))
	info := app.Info(abci.RequestInfo{})
	require.EqualValues(t, 7, info.LastBlockHeight)
	require.Equal(t, source.AppHash(), info.LastBlockAppHash)
}
