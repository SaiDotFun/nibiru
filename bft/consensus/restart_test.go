package consensus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	cmtcons "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/consensus"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

type restartError int64

func (e restartError) Error() string        { return fmt.Sprintf("restart to run block %d", int64(e)) }
func (e restartError) RestartHeight() int64 { return int64(e) }

// refusingApp refuses one height with err and counts the blocks it runs.
type refusingApp struct {
	abci.BaseApplication

	mtx      sync.Mutex
	refuseAt int64
	err      error
	last     int64
	runs     map[int64]int
	// onRefuse runs before the refusal returns.
	onRefuse func()
}

func (a *refusingApp) Info(context.Context, *abci.RequestInfo) (*abci.ResponseInfo, error) {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	return &abci.ResponseInfo{LastBlockHeight: a.last}, nil
}

func (a *refusingApp) FinalizeBlock(ctx context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	if req.Height == a.refuseAt {
		if a.onRefuse != nil {
			a.onRefuse()
		}
		return nil, a.err
	}
	a.runs[req.Height]++
	a.last = req.Height
	return a.BaseApplication.FinalizeBlock(ctx, req)
}

func (a *refusingApp) ran(height int64) int {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	return a.runs[height]
}

type lockedBuffer struct {
	mtx sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return b.buf.String()
}

const refusedHeight = int64(3)

// restartNode is what survives a restart: the application, stores, WAL and key.
type restartNode struct {
	config *cfg.Config
	db     dbm.DB
	pv     *privval.FilePV
	app    *refusingApp
}

func newRestartNode(t *testing.T, refusal error) *restartNode {
	config := ResetConfig("consensus_restart_test")
	t.Cleanup(func() { os.RemoveAll(config.RootDir) })
	return &restartNode{
		config: config,
		db:     dbm.NewMemDB(),
		pv:     loadPrivValidator(config),
		app:    &refusingApp{refuseAt: refusedHeight, err: refusal, runs: map[int64]int{}},
	}
}

func (n *restartNode) state(t *testing.T) (sm.Store, sm.State) {
	stateStore := sm.NewStore(n.db, sm.StoreOptions{})
	state, err := stateStore.LoadFromDBOrGenesisFile(n.config.GenesisFile())
	require.NoError(t, err)
	return stateStore, state
}

func (n *restartNode) consensus(t *testing.T) (*State, *lockedBuffer) {
	_, state := n.state(t)
	cs := newStateWithConfigAndBlockStore(n.config, state, n.pv, n.app, n.db)
	logs := &lockedBuffer{}
	cs.SetLogger(log.NewTMLogger(log.NewSyncWriter(logs)))
	return cs, logs
}

func (n *restartNode) handshake(t *testing.T) error {
	stateStore, state := n.state(t)
	genDoc, err := types.GenesisDocFromFile(n.config.GenesisFile())
	require.NoError(t, err)
	conns := proxy.NewAppConns(proxy.NewLocalClientCreator(n.app), proxy.NopMetrics())
	require.NoError(t, conns.Start())
	defer func() { require.NoError(t, conns.Stop()) }()
	return NewHandshaker(stateStore, state, store.NewBlockStore(n.db), genDoc).Handshake(conns)
}

func (n *restartNode) wal(t *testing.T) (msgs []*TimedWALMessage) {
	data, err := os.ReadFile(n.config.Consensus.WalFile())
	require.NoError(t, err)
	dec := NewWALDecoder(bytes.NewReader(data))
	for {
		msg, err := dec.Decode()
		if err == io.EOF {
			return msgs
		}
		require.NoError(t, err)
		msgs = append(msgs, msg)
	}
}

func waitStopped(t *testing.T, cs *State) {
	select {
	case <-cs.done:
	case <-time.After(30 * time.Second):
		t.Fatal("consensus did not stop")
	}
}

// requireStoppedBeforeRefused checks that the refused block is saved, and that
// nothing which follows a successful apply has run.
func (n *restartNode) requireStoppedBeforeRefused(t *testing.T, cs *State) {
	require.Equal(t, refusedHeight, store.NewBlockStore(n.db).Height())
	_, state := n.state(t)
	require.Equal(t, refusedHeight-1, state.LastBlockHeight)
	require.Zero(t, n.app.ran(refusedHeight))

	require.Equal(t, refusedHeight, cs.GetRoundState().Height)
	require.Equal(t, refusedHeight, n.pv.LastSignState.Height)
	msgs := n.wal(t)
	require.Equal(t, EndHeightMessage{refusedHeight}, msgs[len(msgs)-1].Msg)
}

// requireRestartApplies restarts on an application that accepts the block.
func (n *restartNode) requireRestartApplies(t *testing.T) {
	n.app.refuseAt = 0
	require.NoError(t, n.handshake(t))
	_, state := n.state(t)
	require.Equal(t, refusedHeight, state.LastBlockHeight)

	cs, _ := n.consensus(t)
	require.NoError(t, cs.Start())
	require.Eventually(t, func() bool { return n.app.ran(refusedHeight+1) > 0 }, 30*time.Second, 10*time.Millisecond)
	require.NoError(t, cs.Stop())
	cs.Wait()
	require.Equal(t, 1, n.app.ran(refusedHeight))
}

func TestConsensusStopsForRestart(t *testing.T) {
	n := newRestartNode(t, fmt.Errorf("begin block: %w", restartError(refusedHeight)))
	cs, logs := n.consensus(t)
	require.NoError(t, cs.Start())
	waitStopped(t, cs)

	require.Contains(t, logs.String(), "the node must restart")
	require.NotContains(t, logs.String(), "CONSENSUS FAILURE")
	n.requireStoppedBeforeRefused(t, cs)
	require.NoError(t, cs.Stop())
	cs.Wait()
	n.requireRestartApplies(t)
}

func TestConsensusFailsOnOtherApplyError(t *testing.T) {
	for name, applyErr := range map[string]error{
		"no restart error":     errors.New("listener failed"),
		"restart height above": restartError(refusedHeight + 1),
	} {
		t.Run(name, func(t *testing.T) {
			n := newRestartNode(t, applyErr)
			cs, logs := n.consensus(t)
			require.NoError(t, cs.Start())
			waitStopped(t, cs)
			require.Contains(t, logs.String(), "CONSENSUS FAILURE")
			require.Contains(t, logs.String(), "failed to apply block; error "+applyErr.Error())
			require.NotContains(t, logs.String(), "the node must restart")
			require.NoError(t, cs.Stop())
		})
	}
}

// crashBeforeSave takes the node back to a crash after the votes for the
// refused block were logged and before the block was saved.
func (n *restartNode) crashBeforeSave(t *testing.T) {
	cs, _ := n.consensus(t)
	require.NoError(t, cs.Start())
	waitStopped(t, cs)
	require.NoError(t, cs.Stop())

	require.NoError(t, store.NewBlockStore(n.db).DeleteLatestBlock())
	msgs := n.wal(t)
	var wal bytes.Buffer
	enc := NewWALEncoder(&wal)
	for _, msg := range msgs[:len(msgs)-1] {
		require.NoError(t, enc.Encode(msg))
	}
	require.NoError(t, os.WriteFile(n.config.Consensus.WalFile(), wal.Bytes(), 0o600))
}

// A node starts and stops consensus through the reactor. Stop must return even
// though the receive routine never ran.
func TestWALCatchupStopsForRestart(t *testing.T) {
	for _, afterBlockSync := range []bool{false, true} {
		t.Run(fmt.Sprintf("afterBlockSync=%t", afterBlockSync), func(t *testing.T) {
			n := newRestartNode(t, restartError(refusedHeight))
			n.crashBeforeSave(t)

			cs, logs := n.consensus(t)
			conR := NewReactor(cs, afterBlockSync)
			conR.SetLogger(cs.Logger)
			conR.SetSwitch(p2p.MakeSwitch(n.config.P2P, 1, func(_ int, sw *p2p.Switch) *p2p.Switch { return sw }))
			require.NoError(t, conR.Start())
			if afterBlockSync {
				_, state := n.state(t)
				conR.SwitchToConsensus(state, false)
			}
			waitStopped(t, cs)
			require.Contains(t, logs.String(), "the node must restart")
			require.NotContains(t, logs.String(), "proceeding to start state anyway")
			n.requireStoppedBeforeRefused(t, cs)

			stopped := make(chan error, 1)
			go func() { stopped <- conR.Stop() }()
			requireReactorStopped(t, stopped)
			require.False(t, cs.IsRunning())
			n.requireRestartApplies(t)
		})
	}
}

func requireReactorStopped(t *testing.T, stopped <-chan error) {
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the consensus reactor did not stop")
	}
}

// The application signals the stop while it refuses the block, so the node can
// already wait for consensus before the refusal returns.
func TestStopWhileBlockIsRefused(t *testing.T) {
	for _, walCatchup := range []bool{false, true} {
		t.Run(fmt.Sprintf("walCatchup=%t", walCatchup), func(t *testing.T) {
			n := newRestartNode(t, restartError(refusedHeight))
			if walCatchup {
				n.crashBeforeSave(t)
			}
			cs, logs := n.consensus(t)
			conR := NewReactor(cs, walCatchup)
			conR.SetLogger(cs.Logger)
			conR.SetSwitch(p2p.MakeSwitch(n.config.P2P, 1, func(_ int, sw *p2p.Switch) *p2p.Switch { return sw }))
			stopped := make(chan error, 1)
			n.app.onRefuse = func() {
				go func() { stopped <- conR.Stop() }()
				for cs.IsRunning() {
					time.Sleep(time.Millisecond)
				}
			}
			require.NoError(t, conR.Start())
			if walCatchup {
				_, state := n.state(t)
				conR.SwitchToConsensus(state, false)
			}
			requireReactorStopped(t, stopped)
			require.NotContains(t, logs.String(), "CONSENSUS FAILURE")
			n.requireStoppedBeforeRefused(t, cs)
			n.requireRestartApplies(t)
		})
	}
}

func TestWALCatchupPanicsOnOtherApplyError(t *testing.T) {
	n := newRestartNode(t, restartError(refusedHeight))
	n.crashBeforeSave(t)

	n.app.err = errors.New("listener failed")
	cs, _ := n.consensus(t)
	require.PanicsWithValue(t, "failed to apply block; error listener failed", func() { _ = cs.Start() })
	require.NoError(t, cs.timeoutTicker.Stop())
	require.NoError(t, cs.wal.Stop())
}

// The handshake can reach the refused block when the application is behind.
func TestHandshakeReturnsRestartError(t *testing.T) {
	n := newRestartNode(t, restartError(refusedHeight))
	cs, _ := n.consensus(t)
	require.NoError(t, cs.Start())
	waitStopped(t, cs)
	require.NoError(t, cs.Stop())

	n.app.last = refusedHeight - 2
	require.True(t, sm.NeedsRestart(n.handshake(t), refusedHeight))
	n.requireStoppedBeforeRefused(t, cs)
	n.requireRestartApplies(t)
}

// countingReactor counts the Receive calls that have not returned.
type countingReactor struct {
	*Reactor
	receiving atomic.Int32
}

func (r *countingReactor) Receive(e p2p.Envelope) {
	r.receiving.Add(1)
	defer r.receiving.Add(-1)
	r.Reactor.Receive(e)
}

// silentReactor has the consensus channels and ignores what it receives.
type silentReactor struct{ p2p.BaseReactor }

func (*silentReactor) GetChannels() []*p2p.ChannelDescriptor {
	return (*Reactor)(nil).GetChannels()
}

// Nobody reads peerMsgQueue after the stop, so a peer that keeps sending fills
// it and blocks Receive. The switch must stop anyway.
func TestSwitchStopsWithFullPeerQueue(t *testing.T) {
	n := newRestartNode(t, restartError(refusedHeight))
	cs, _ := n.consensus(t)
	conR := &countingReactor{Reactor: NewReactor(cs, false)}
	conR.SetLogger(cs.Logger)
	silent := &silentReactor{}
	silent.BaseReactor = *p2p.NewBaseReactor("silent", silent)
	reactors := []p2p.Reactor{conR, silent}
	switches := p2p.MakeConnectedSwitches(n.config.P2P, 2, func(i int, sw *p2p.Switch) *p2p.Switch {
		sw.AddReactor("CONSENSUS", reactors[i])
		return sw
	}, p2p.Connect2Switches)
	waitStopped(t, cs)

	vote := &types.Vote{
		Type:             cmtproto.PrevoteType,
		Height:           refusedHeight,
		ValidatorAddress: make([]byte, 20),
		Signature:        make([]byte, 64),
	}
	require.NoError(t, vote.ValidateBasic())
	peer := switches[1].Peers().List()[0]
	go func() {
		for peer.IsRunning() {
			peer.Send(p2p.Envelope{ChannelID: VoteChannel, Message: &cmtcons.Vote{Vote: vote.ToProto()}})
		}
	}()
	require.Eventually(t, func() bool {
		return len(cs.peerMsgQueue) == cap(cs.peerMsgQueue) && conR.receiving.Load() == 1
	}, 30*time.Second, 10*time.Millisecond)

	stopped := make(chan error, 1)
	go func() { stopped <- switches[0].Stop() }()
	requireReactorStopped(t, stopped)
	require.EqualValues(t, 1, conR.receiving.Load(), "Receive was not blocked")

	// Release Receive and the sender.
	<-cs.peerMsgQueue
	require.NoError(t, switches[1].Stop())
	n.requireStoppedBeforeRefused(t, cs)
	n.requireRestartApplies(t)
}
