package node

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const syncedHeight = 41

// syncedApp is an application that restored a snapshot at syncedHeight and
// commits blocks from there.
type syncedApp struct {
	abci.BaseApplication
	height int64
}

func (a *syncedApp) Info(context.Context, *abci.RequestInfo) (*abci.ResponseInfo, error) {
	return &abci.ResponseInfo{LastBlockHeight: a.height, LastBlockAppHash: []byte("synced")}, nil
}

func (a *syncedApp) FinalizeBlock(context.Context, *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	return &abci.ResponseFinalizeBlock{AppHash: []byte("synced")}, nil
}

func (a *syncedApp) Commit(context.Context, *abci.RequestCommit) (*abci.ResponseCommit, error) {
	a.height++
	return &abci.ResponseCommit{}, nil
}

// failingDB is a database whose synced writes fail while fail is set.
type failingDB struct {
	dbm.DB
	fail bool
}

func (db *failingDB) SetSync(k, v []byte) error {
	if db.fail {
		return errors.New("stopped")
	}
	return db.DB.SetSync(k, v)
}

// syncedNode holds the files of a node that finished state sync, and what the
// sync returned.
type syncedNode struct {
	t      *testing.T
	config *cfg.Config
	dbs    map[string]dbm.DB
	app    *syncedApp
	pv     *privval.FilePV
	state  sm.State
	commit *types.Commit
}

func newSyncedNode(t *testing.T, voteExtensions bool) *syncedNode {
	config := test.ResetTestRoot("node_statesync_restart_test")
	t.Cleanup(func() { os.RemoveAll(config.RootDir) })
	config.RPC.GRPCListenAddress = ""
	n := &syncedNode{t: t, config: config, dbs: map[string]dbm.DB{}, app: &syncedApp{height: syncedHeight}}
	n.pv = privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())

	genesis, err := DefaultGenesisDocProviderFunc(config)()
	require.NoError(t, err)
	n.state, err = sm.MakeGenesisState(genesis)
	require.NoError(t, err)
	hash := bytes.Repeat([]byte{1}, 32)
	n.state.LastBlockID = types.BlockID{Hash: hash, PartSetHeader: types.PartSetHeader{Total: 1, Hash: hash}}
	n.state.LastBlockHeight, n.state.AppHash = syncedHeight, []byte("synced")
	n.state.LastValidators = n.state.Validators.Copy()
	if voteExtensions {
		n.state.ConsensusParams.ABCI.VoteExtensionsEnableHeight = 1
	}
	n.commit, err = test.MakeCommit(n.state.LastBlockID, syncedHeight, 0, n.state.LastValidators,
		[]types.PrivValidator{n.pv}, n.state.ChainID, time.Now())
	require.NoError(t, err)
	return n
}

func (n *syncedNode) db(ctx *cfg.DBContext) (dbm.DB, error) {
	if n.dbs[ctx.ID] == nil {
		n.dbs[ctx.ID] = dbm.NewMemDB()
	}
	return n.dbs[ctx.ID], nil
}

func (n *syncedNode) stores() (sm.Store, *store.BlockStore) {
	blocks, stateDB, err := initDBs(n.config, n.db)
	require.NoError(n.t, err)
	return sm.NewStore(stateDB, sm.StoreOptions{}), blocks
}

func (n *syncedNode) sync() {
	states, blocks := n.stores()
	require.NoError(n.t, bootstrapStores(states, blocks, n.state, n.commit))
}

// start builds the node, which runs the handshake and checks the stores.
func (n *syncedNode) start() {
	key, err := p2p.LoadOrGenNodeKey(n.config.NodeKeyFile())
	require.NoError(n.t, err)
	_, err = NewNode(n.config, n.pv, key, proxy.NewLocalClientCreator(n.app),
		DefaultGenesisDocProviderFunc(n.config), n.db,
		DefaultMetricsProvider(n.config.Instrumentation), log.NewNopLogger())
	require.NoError(n.t, err)
}

func (n *syncedNode) requireSavedHeight(want int64) {
	states, _ := n.stores()
	got, err := states.GetOfflineStateSyncHeight()
	require.NoError(n.t, err)
	require.Equal(n.t, want, got)
}

// A node may stop after state sync ends and before it stores its first block.
// It must start again, as often as that happens.
func TestNodeRestartsAfterStateSyncWithoutBlock(t *testing.T) {
	for name, voteExtensions := range map[string]bool{"plain": false, "vote extensions": true} {
		t.Run(name, func(t *testing.T) {
			n := newSyncedNode(t, voteExtensions)
			n.sync()
			for i := 0; i < 3; i++ {
				require.NotPanics(t, n.start)
				n.requireSavedHeight(syncedHeight)
			}
		})
	}
}

// The node stops after it stored its first block and before it saved the state.
func TestNodeRestartsWithFirstBlockAfterStateSync(t *testing.T) {
	n := newSyncedNode(t, false)
	n.sync()
	n.start()

	block, err := n.state.MakeBlock(syncedHeight+1, nil, n.commit, nil, n.pv.GetAddress())
	require.NoError(t, err)
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	id := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
	seen, err := test.MakeCommit(id, block.Height, 0, n.state.Validators, []types.PrivValidator{n.pv}, n.state.ChainID, time.Now())
	require.NoError(t, err)
	_, blocks := n.stores()
	blocks.SaveBlock(block, parts, seen)
	n.requireSavedHeight(syncedHeight)

	for i := 0; i < 2; i++ {
		require.NotPanics(t, n.start)
		n.requireSavedHeight(0)
	}
	states, _ := n.stores()
	state, err := states.Load()
	require.NoError(t, err)
	require.Equal(t, block.Height, state.LastBlockHeight)

	n.dbs["blockstore"] = dbm.NewMemDB()
	require.Panics(t, n.start, "the block store lost its blocks")
}

// The writes stop before the state is saved. The node must not look synced, and
// the same bootstrap must work when it is repeated.
func TestStateSyncStopsBeforeState(t *testing.T) {
	n := newSyncedNode(t, false)
	blockDB := &failingDB{DB: dbm.NewMemDB(), fail: true}
	n.dbs["blockstore"] = blockDB
	states, blocks := n.stores()
	require.Error(t, bootstrapStores(states, blocks, n.state, n.commit))
	requireNoState := func() {
		states, blocks := n.stores()
		state, err := states.Load()
		require.NoError(t, err)
		require.True(t, state.IsEmpty(), "the state is saved without its commit")
		_, err = states.GetOfflineStateSyncHeight()
		require.Error(t, err)
		require.True(t, blocks.IsEmpty())
	}
	requireNoState()

	// Now the commit is saved, but not the state.
	blockDB.fail = false
	require.NoError(t, blocks.SaveSeenCommit(syncedHeight, n.commit))
	requireNoState()

	n.sync()
	require.NotPanics(t, n.start)
}

func TestNodeRefusesLostBlockStore(t *testing.T) {
	const later = syncedHeight + 9
	for name, lose := range map[string]func(sm.Store, *syncedNode) error{
		"no state sync": func(states sm.Store, _ *syncedNode) error {
			return states.SetOfflineStateSyncHeight(0)
		},
		"state after the saved height": func(states sm.Store, n *syncedNode) error {
			n.state.LastBlockHeight, n.app.height = later, later
			return states.Save(n.state)
		},
		"saved height after the state": func(states sm.Store, _ *syncedNode) error {
			return states.SetOfflineStateSyncHeight(later)
		},
		"commit of the synced height": func(_ sm.Store, n *syncedNode) error {
			n.dbs["blockstore"] = dbm.NewMemDB()
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newSyncedNode(t, false)
			n.sync()
			require.NotPanics(t, n.start)
			states, _ := n.stores()
			require.NoError(t, lose(states, n))
			for i := 0; i < 2; i++ {
				require.Panics(t, n.start)
			}
		})
	}
}
