package blocksync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/consensus"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	mpmocks "github.com/NibiruChain/nibiru/v2/bft/mempool/mocks"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
)

type restartError int64

func (e restartError) Error() string        { return fmt.Sprintf("restart to run block %d", int64(e)) }
func (e restartError) RestartHeight() int64 { return int64(e) }

// refusingApp refuses one height with err and counts the blocks it runs. Read
// it only when block sync has stopped.
type refusingApp struct {
	abci.BaseApplication
	refuseAt int64
	err      error
	last     int64
	runs     map[int64]int
}

func (a *refusingApp) Info(context.Context, *abci.RequestInfo) (*abci.ResponseInfo, error) {
	return &abci.ResponseInfo{LastBlockHeight: a.last}, nil
}

func (a *refusingApp) FinalizeBlock(ctx context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	if req.Height == a.refuseAt {
		return nil, a.err
	}
	a.runs[req.Height]++
	a.last = req.Height
	return a.BaseApplication.FinalizeBlock(ctx, req)
}

func TestBlockSyncApplyErrors(t *testing.T) {
	const refused, tip = int64(5), int64(20)
	for name, tc := range map[string]struct {
		err     error
		restart bool
	}{
		"restart error stops": {fmt.Errorf("begin block: %w", restartError(refused)), true},
		"other error panics":  {errors.New("listener failed"), false},
	} {
		t.Run(name, func(t *testing.T) {
			config = test.ResetTestRoot("blocksync_restart_test")
			defer os.RemoveAll(config.RootDir)
			genDoc, privVals := genesisDocWithValsPowers([]int64{30})
			provider := newReactor(t, log.TestingLogger(), genDoc, privVals, tip)
			defer func() { require.NoError(t, provider.app.Stop()) }()

			app := &refusingApp{refuseAt: refused, err: tc.err, runs: map[int64]int{}}
			conns := proxy.NewAppConns(proxy.NewLocalClientCreator(app), proxy.NopMetrics())
			require.NoError(t, conns.Start())
			defer func() { require.NoError(t, conns.Stop()) }()
			db := dbm.NewMemDB()
			stateStore := sm.NewStore(db, sm.StoreOptions{})
			blockStore := store.NewBlockStore(db)
			state, err := stateStore.LoadFromDBOrGenesisDoc(genDoc)
			require.NoError(t, err)
			require.NoError(t, stateStore.Save(state))
			mp := &mpmocks.Mempool{}
			mp.On("Lock").Return()
			mp.On("Unlock").Return()
			mp.On("FlushAppConn").Return(nil)
			mp.On("Update", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
			blockExec := sm.NewBlockExecutor(stateStore, log.TestingLogger(), conns.Consensus(), mp, sm.EmptyEvidencePool{}, blockStore)

			// Block sync stays off at the start, so that the test can run the pool
			// routine itself and see a panic.
			syncing := NewReactor(state, blockExec, blockStore, false, NopMetrics(), 0)
			syncing.SetLogger(log.TestingLogger())
			reactors := []p2p.Reactor{provider.reactor, syncing}
			switches := p2p.MakeConnectedSwitches(config.P2P, 2, func(i int, s *p2p.Switch) *p2p.Switch {
				s.AddReactor("BLOCKSYNC", reactors[i])
				return s
			}, p2p.Connect2Switches)
			defer func() {
				for _, s := range switches {
					require.NoError(t, s.Stop())
				}
			}()
			syncing.blockSync.Store(true)
			require.NoError(t, syncing.pool.Start())
			syncing.BroadcastStatusRequest()

			finished := make(chan any, 1)
			go func() {
				defer func() { finished <- recover() }()
				syncing.poolRoutine(false)
			}()
			var panicked any
			select {
			case panicked = <-finished:
			case <-time.After(60 * time.Second):
				t.Fatal("block sync did not stop")
			}

			require.Equal(t, refused, blockStore.Height())
			state, err = stateStore.Load()
			require.NoError(t, err)
			require.Equal(t, refused-1, state.LastBlockHeight)
			require.Zero(t, app.runs[refused])
			if !tc.restart {
				require.Contains(t, panicked, "Failed to process committed block")
				require.Contains(t, panicked, "listener failed")
				return
			}
			require.Nil(t, panicked)
			require.False(t, syncing.pool.IsRunning())

			// A restart applies the saved block once.
			app.refuseAt = 0
			require.NoError(t, consensus.NewHandshaker(stateStore, state, blockStore, genDoc).Handshake(conns))
			state, err = stateStore.Load()
			require.NoError(t, err)
			require.Equal(t, refused, state.LastBlockHeight)
			require.Equal(t, 1, app.runs[refused])
		})
	}
}
