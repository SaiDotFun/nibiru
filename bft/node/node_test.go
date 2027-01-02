package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/consensus"
	"github.com/NibiruChain/nibiru/v2/bft/crypto"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/evidence"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtrand "github.com/NibiruChain/nibiru/v2/bft/libs/rand"
	mempl "github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/p2p/conn"
	p2pmock "github.com/NibiruChain/nibiru/v2/bft/p2p/mock"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	cmttime "github.com/NibiruChain/nibiru/v2/bft/types/time"
)

func TestNodeStartStop(t *testing.T) {
	config := test.ResetTestRoot("node_node_test")
	defer os.RemoveAll(config.RootDir)
	config.RPC.GRPCListenAddress = ""

	// create & start node
	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)
	err = n.Start()
	require.NoError(t, err)

	t.Logf("Started node %v", n.sw.NodeInfo())

	// wait for the node to produce a block
	blocksSub, err := n.EventBus().Subscribe(context.Background(), "node_test", types.EventQueryNewBlock)
	require.NoError(t, err)
	select {
	case <-blocksSub.Out():
	case <-blocksSub.Canceled():
		t.Fatal("blocksSub was canceled")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the node to produce a block")
	}

	// stop the node
	go func() {
		err = n.Stop()
		require.NoError(t, err)
	}()

	select {
	case <-n.Quit():
	case <-time.After(5 * time.Second):
		pid := os.Getpid()
		p, err := os.FindProcess(pid)
		if err != nil {
			panic(err)
		}
		err = p.Signal(syscall.SIGABRT)
		fmt.Println(err)
		t.Fatal("timed out waiting for shutdown")
	}
}

type consensusSignerProbe struct {
	types.PrivValidator
	askedForKey bool
}

func (p *consensusSignerProbe) GetPubKey() (crypto.PubKey, error) {
	p.askedForKey = true
	return p.PrivValidator.GetPubKey()
}

func TestWithConsensusSigner(t *testing.T) {
	pv := types.NewMockPV()
	n := &Node{privValidator: &pv, consensusState: new(consensus.State)}
	probe := &consensusSignerProbe{}
	WithConsensusSigner(func(selected types.PrivValidator) types.PrivValidator {
		require.Same(t, &pv, selected)
		probe.PrivValidator = selected
		return probe
	})(n)
	// Consensus asks its signer for the key when it installs it.
	require.True(t, probe.askedForKey)
	require.Same(t, &pv, n.PrivValidator())
}

// closerPV records whether the switch was still running when it was closed.
type closerPV struct {
	types.PrivValidator
	sw             *p2p.Switch
	closedBeforeSw bool
}

func (pv *closerPV) Close() error {
	pv.closedBeforeSw = pv.sw.IsRunning()
	return nil
}

// Stopping the switch waits for consensus, which may be waiting on the signer.
func TestNodeStopClosesPrivValidatorBeforeSwitch(t *testing.T) {
	config := test.ResetTestRoot("node_close_priv_val_test")
	defer os.RemoveAll(config.RootDir)
	config.RPC.GRPCListenAddress = ""

	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)
	pv := &closerPV{PrivValidator: n.privValidator, sw: n.sw}
	n.privValidator = pv
	require.NoError(t, n.Start())
	require.NoError(t, n.Stop())
	require.True(t, pv.closedBeforeSw)
}

func TestNodeRPCWebSocketCompression(t *testing.T) {
	for _, tc := range []struct {
		name   string
		enable bool
		offer  bool
	}{
		{name: "default server", offer: true},
		{name: "client offers compression", enable: true, offer: true},
		{name: "client omits compression", enable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := test.ResetTestRoot("node_rpc_websocket_compression")
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(config.RootDir)) })
			config.P2P.PexReactor = false
			config.P2P.ListenAddress = "tcp://127.0.0.1:0"
			config.RPC = cfg.DefaultRPCConfig()
			config.RPC.ListenAddress = "tcp://127.0.0.1:0"
			if tc.enable {
				config.RPC.WebSocketCompression = true
			}

			n, err := DefaultNewNode(config, log.TestingLogger())
			require.NoError(t, err)
			require.NoError(t, n.Start())
			t.Cleanup(func() { require.NoError(t, n.Stop()) })
			require.Len(t, n.rpcListeners, 1)
			url := "ws://" + n.rpcListeners[0].Addr().String() + "/websocket"

			var received bytes.Buffer
			var netDialer net.Dialer
			dialer := websocket.Dialer{
				HandshakeTimeout:  5 * time.Second,
				EnableCompression: tc.offer,
				NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := netDialer.DialContext(ctx, network, addr)
					if err != nil {
						return nil, err
					}
					return &webSocketReadRecorder{Conn: conn, reader: io.TeeReader(conn, &received)}, nil
				},
			}
			conn, upgrade, err := dialer.Dial(url, nil)
			require.NoError(t, err)
			defer conn.Close()

			extensions := upgrade.Header.Get("Sec-WebSocket-Extensions")
			compressed := tc.enable && tc.offer
			if compressed {
				require.Contains(t, extensions, "permessage-deflate")
			} else {
				require.Empty(t, extensions)
			}

			req, err := rpctypes.MapToRequest(rpctypes.JSONRPCStringID("status"), "status", nil)
			require.NoError(t, err)
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			require.NoError(t, conn.WriteJSON(req))
			var resp rpctypes.RPCResponse
			require.NoError(t, conn.ReadJSON(&resp))
			require.Nil(t, resp.Error)
			require.NotEmpty(t, resp.Result)

			const eventType = "compression-test"
			filter := eventsearch.LiveFilter{Any: []eventsearch.Filter{{Type: eventType}}}
			req, err = rpctypes.MapToRequest(rpctypes.JSONRPCStringID("filter"), "subscribe", map[string]any{"filter": filter})
			require.NoError(t, err)
			require.NoError(t, conn.WriteJSON(req))
			require.NoError(t, conn.ReadJSON(&resp))
			require.Nil(t, resp.Error)

			require.NoError(t, n.EventBus().PublishEventNewBlockEvents(types.EventDataNewBlockEvents{
				Height: 10,
				Events: []abci.Event{{Type: eventType}},
			}))
			require.NoError(t, conn.ReadJSON(&resp))
			require.Nil(t, resp.Error)
			require.Equal(t, rpctypes.JSONRPCStringID("filter"), resp.ID)
			var frame coretypes.ResultFilteredEvents
			require.NoError(t, cmtjson.Unmarshal(resp.Result, &frame))
			require.EqualValues(t, 10, frame.Height)
			require.Len(t, frame.Events, 1)
			require.Contains(t, frame.Events[0].Event, eventType)

			raw := bufio.NewReader(&received)
			_, err = http.ReadResponse(raw, nil)
			require.NoError(t, err)
			// The filter event follows the status response and subscription acknowledgment.
			const rsv1 = 0x40
			require.Equal(t, compressed, webSocketTextFrameHeader(t, raw, 3)&rsv1 != 0)
		})
	}
}

type webSocketReadRecorder struct {
	net.Conn
	reader io.Reader
}

func (c *webSocketReadRecorder) Read(p []byte) (int, error) { return c.reader.Read(p) }

func webSocketTextFrameHeader(t *testing.T, r *bufio.Reader, ordinal int) byte {
	t.Helper()
	for {
		first, err := r.ReadByte()
		require.NoError(t, err)
		if first&0x0f == websocket.TextMessage {
			ordinal--
			if ordinal == 0 {
				return first
			}
		}
		second, err := r.ReadByte()
		require.NoError(t, err)
		require.Zero(t, second&0x80, "server frames are unmasked")
		length := int64(second)
		switch length {
		case 126:
			var extended uint16
			require.NoError(t, binary.Read(r, binary.BigEndian, &extended))
			length = int64(extended)
		case 127:
			require.NoError(t, binary.Read(r, binary.BigEndian, &length))
			require.GreaterOrEqual(t, length, int64(0))
		}
		_, err = io.CopyN(io.Discard, r, length)
		require.NoError(t, err)
	}
}

func TestNodeStartsWithoutEventSearch(t *testing.T) {
	for _, discard := range []bool{true, false} {
		t.Run(fmt.Sprintf("discard_responses=%t", discard), func(t *testing.T) {
			config := test.ResetTestRoot("node_without_event_search")
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(config.RootDir)) })
			// The address book writes on shutdown and can race with test root cleanup.
			config.P2P.PexReactor = false
			config.P2P.ListenAddress = "tcp://127.0.0.1:0"
			config.RPC.ListenAddress = ""
			config.RPC.GRPCListenAddress = ""
			config.Storage.DiscardABCIResponses = discard
			n, err := DefaultNewNode(config, log.TestingLogger())
			require.NoError(t, err)
			attempted := false
			n.eventSearchDBProvider = func(*cfg.DBContext) (dbm.DB, error) {
				attempted = true
				return nil, errors.New("unavailable event search database")
			}
			require.NoError(t, n.Start())
			t.Cleanup(func() { require.NoError(t, n.Stop()) })
			require.Nil(t, n.eventSearch)
			require.Equal(t, !discard, attempted)
		})
	}
}

func TestSplitAndTrimEmpty(t *testing.T) {
	testCases := []struct {
		s        string
		sep      string
		cutset   string
		expected []string
	}{
		{"a,b,c", ",", " ", []string{"a", "b", "c"}},
		{" a , b , c ", ",", " ", []string{"a", "b", "c"}},
		{" a, b, c ", ",", " ", []string{"a", "b", "c"}},
		{" a, ", ",", " ", []string{"a"}},
		{"   ", ",", " ", []string{}},
	}

	for _, tc := range testCases {
		assert.Equal(t, tc.expected, splitAndTrimEmpty(tc.s, tc.sep, tc.cutset), "%s", tc.s)
	}
}

func TestNodeDelayedStart(t *testing.T) {
	config := test.ResetTestRoot("node_delayed_start_test")
	defer os.RemoveAll(config.RootDir)
	config.RPC.GRPCListenAddress = ""
	now := cmttime.Now()

	// create & start node
	n, err := DefaultNewNode(config, log.TestingLogger())
	n.GenesisDoc().GenesisTime = now.Add(2 * time.Second)
	require.NoError(t, err)

	err = n.Start()
	require.NoError(t, err)
	defer n.Stop() //nolint:errcheck // ignore for tests

	startTime := cmttime.Now()
	assert.Equal(t, true, startTime.After(n.GenesisDoc().GenesisTime))
}

func TestNodeSetAppVersion(t *testing.T) {
	config := test.ResetTestRoot("node_app_version_test")
	defer os.RemoveAll(config.RootDir)

	// create & start node
	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)

	// default config uses the kvstore app
	appVersion := kvstore.AppVersion

	// check version is set in state
	state, err := n.stateStore.Load()
	require.NoError(t, err)
	assert.Equal(t, state.Version.Consensus.App, appVersion)

	// check version is set in node info
	assert.Equal(t, n.nodeInfo.(p2p.DefaultNodeInfo).ProtocolVersion.App, appVersion)
}

func TestPprofServer(t *testing.T) {
	config := test.ResetTestRoot("node_pprof_test")
	defer os.RemoveAll(config.RootDir)
	config.RPC.GRPCListenAddress = ""
	config.RPC.PprofListenAddress = testFreeAddr(t)

	// should not work yet
	_, err := http.Get("http://" + config.RPC.PprofListenAddress) //nolint: bodyclose
	assert.Error(t, err)

	n, err := DefaultNewNode(config, log.TestingLogger())
	assert.NoError(t, err)
	assert.NoError(t, n.Start())
	defer func() {
		require.NoError(t, n.Stop())
	}()
	assert.NotNil(t, n.pprofSrv)

	// Start does not wait until the pprof server listens.
	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", config.RPC.PprofListenAddress)
		if err != nil {
			return false
		}
		return conn.Close() == nil
	}, 10*time.Second, 5*time.Millisecond, "the pprof server listens")

	resp, err := http.Get("http://" + config.RPC.PprofListenAddress + "/debug/pprof")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
}

func TestNodeSetPrivValTCP(t *testing.T) {
	addr := "tcp://" + testFreeAddr(t)

	config := test.ResetTestRoot("node_priv_val_tcp_test")
	defer os.RemoveAll(config.RootDir)
	config.PrivValidatorListenAddr = addr

	dialer := privval.DialTCPFn(addr, 100*time.Millisecond, ed25519.GenPrivKey())
	dialerEndpoint := privval.NewSignerDialerEndpoint(
		log.TestingLogger(),
		dialer,
	)
	privval.SignerDialerEndpointTimeoutReadWrite(100 * time.Millisecond)(dialerEndpoint)

	signerServer := privval.NewSignerServer(
		dialerEndpoint,
		test.DefaultTestChainID,
		types.NewMockPV(),
	)

	go func() {
		err := signerServer.Start()
		if err != nil {
			panic(err)
		}
	}()
	defer signerServer.Stop() //nolint:errcheck // ignore for tests

	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)
	assert.IsType(t, &privval.RetrySignerClient{}, n.PrivValidator())
}

// address without a protocol must result in error
func TestPrivValidatorListenAddrNoProtocol(t *testing.T) {
	addrNoPrefix := testFreeAddr(t)

	config := test.ResetTestRoot("node_priv_val_tcp_test")
	defer os.RemoveAll(config.RootDir)
	config.PrivValidatorListenAddr = addrNoPrefix

	_, err := DefaultNewNode(config, log.TestingLogger())
	assert.Error(t, err)
}

func TestNodeSetPrivValIPC(t *testing.T) {
	tmpfile := "/tmp/kms." + cmtrand.Str(6) + ".sock"
	defer os.Remove(tmpfile) // clean up

	config := test.ResetTestRoot("node_priv_val_tcp_test")
	defer os.RemoveAll(config.RootDir)
	config.PrivValidatorListenAddr = "unix://" + tmpfile

	dialer := privval.DialUnixFn(tmpfile)
	dialerEndpoint := privval.NewSignerDialerEndpoint(
		log.TestingLogger(),
		dialer,
	)
	privval.SignerDialerEndpointTimeoutReadWrite(100 * time.Millisecond)(dialerEndpoint)

	pvsc := privval.NewSignerServer(
		dialerEndpoint,
		test.DefaultTestChainID,
		types.NewMockPV(),
	)

	go func() {
		err := pvsc.Start()
		require.NoError(t, err)
	}()
	defer pvsc.Stop() //nolint:errcheck // ignore for tests

	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)
	assert.IsType(t, &privval.RetrySignerClient{}, n.PrivValidator())
}

// testFreeAddr claims a free port so we don't block on listener being ready.
func testFreeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	return fmt.Sprintf("127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)
}

// create a proposal block using real and full
// mempool and evidence pool and validate it.
func TestCreateProposalBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := test.ResetTestRoot("node_create_proposal")
	defer os.RemoveAll(config.RootDir)
	cc := proxy.NewLocalClientCreator(kvstore.NewInMemoryApplication())
	proxyApp := proxy.NewAppConns(cc, proxy.NopMetrics())
	err := proxyApp.Start()
	require.Nil(t, err)
	defer proxyApp.Stop() //nolint:errcheck // ignore for tests

	logger := log.TestingLogger()

	var height int64 = 1
	state, stateDB, privVals := state(1, height)
	stateStore := sm.NewStore(stateDB, sm.StoreOptions{
		DiscardABCIResponses: false,
	})
	var (
		partSize uint32 = 256
		maxBytes int64  = 16384
	)
	maxEvidenceBytes := maxBytes / 2
	state.ConsensusParams.Block.MaxBytes = maxBytes
	state.ConsensusParams.Evidence.MaxBytes = maxEvidenceBytes
	proposerAddr, _ := state.Validators.GetByIndex(0)

	// Make Mempool
	memplMetrics := mempl.NopMetrics()
	mempool := mempl.NewCListMempool(config.Mempool,
		proxyApp.Mempool(),
		state.LastBlockHeight,
		mempl.WithMetrics(memplMetrics),
		mempl.WithPreCheck(sm.TxPreCheck(state)),
		mempl.WithPostCheck(sm.TxPostCheck(state)))

	// Make EvidencePool
	evidenceDB := dbm.NewMemDB()
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	evidencePool, err := evidence.NewPool(evidenceDB, stateStore, blockStore)
	require.NoError(t, err)
	evidencePool.SetLogger(logger)

	// fill the evidence pool with more evidence
	// than can fit in a block
	var currentBytes int64
	for currentBytes <= maxEvidenceBytes {
		ev, err := types.NewMockDuplicateVoteEvidenceWithValidator(height, time.Now(), privVals[0], "test-chain")
		require.NoError(t, err)
		currentBytes += int64(len(ev.Bytes()))
		evidencePool.ReportConflictingVotes(ev.VoteA, ev.VoteB)
	}

	evList, size := evidencePool.PendingEvidence(state.ConsensusParams.Evidence.MaxBytes)
	require.Less(t, size, state.ConsensusParams.Evidence.MaxBytes+1)
	evData := &types.EvidenceData{Evidence: evList}
	require.EqualValues(t, size, evData.ByteSize())

	// fill the mempool with more txs
	// than can fit in a block
	txLength := 100
	for i := 0; i <= int(maxBytes)/txLength; i++ {
		tx := cmtrand.Bytes(txLength)
		err := mempool.CheckTx(tx, nil, mempl.TxInfo{})
		assert.NoError(t, err)
	}

	blockExec := sm.NewBlockExecutor(
		stateStore,
		logger,
		proxyApp.Consensus(),
		mempool,
		evidencePool,
		blockStore,
	)

	extCommit := &types.ExtendedCommit{Height: height - 1}
	block, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		state,
		extCommit,
		proposerAddr,
	)
	require.NoError(t, err)

	// check that the part set does not exceed the maximum block size
	partSet, err := block.MakePartSet(partSize)
	require.NoError(t, err)
	assert.Less(t, partSet.ByteSize(), maxBytes)

	partSetFromHeader := types.NewPartSetFromHeader(partSet.Header())
	for partSetFromHeader.Count() < partSetFromHeader.Total() {
		added, err := partSetFromHeader.AddPart(partSet.GetPart(int(partSetFromHeader.Count())))
		require.NoError(t, err)
		require.True(t, added)
	}
	assert.EqualValues(t, partSetFromHeader.ByteSize(), partSet.ByteSize())

	err = blockExec.ValidateBlock(state, block)
	assert.NoError(t, err)
}

func TestMaxProposalBlockSize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	config := test.ResetTestRoot("node_create_proposal")
	defer os.RemoveAll(config.RootDir)
	cc := proxy.NewLocalClientCreator(kvstore.NewInMemoryApplication())
	proxyApp := proxy.NewAppConns(cc, proxy.NopMetrics())
	err := proxyApp.Start()
	require.Nil(t, err)
	defer proxyApp.Stop() //nolint:errcheck // ignore for tests

	logger := log.TestingLogger()

	var height int64 = 1
	state, stateDB, _ := state(1, height)
	stateStore := sm.NewStore(stateDB, sm.StoreOptions{
		DiscardABCIResponses: false,
	})
	var maxBytes int64 = 16384
	var partSize uint32 = 256
	state.ConsensusParams.Block.MaxBytes = maxBytes
	proposerAddr, _ := state.Validators.GetByIndex(0)

	// Make Mempool
	memplMetrics := mempl.NopMetrics()
	mempool := mempl.NewCListMempool(config.Mempool,
		proxyApp.Mempool(),
		state.LastBlockHeight,
		mempl.WithMetrics(memplMetrics),
		mempl.WithPreCheck(sm.TxPreCheck(state)),
		mempl.WithPostCheck(sm.TxPostCheck(state)))

	blockStore := store.NewBlockStore(dbm.NewMemDB())

	// fill the mempool with one txs just below the maximum size
	txLength := int(types.MaxDataBytesNoEvidence(maxBytes, 1))
	tx := cmtrand.Bytes(txLength - 4) // to account for the varint
	err = mempool.CheckTx(tx, nil, mempl.TxInfo{})
	assert.NoError(t, err)

	blockExec := sm.NewBlockExecutor(
		stateStore,
		logger,
		proxyApp.Consensus(),
		mempool,
		sm.EmptyEvidencePool{},
		blockStore,
	)

	extCommit := &types.ExtendedCommit{Height: height - 1}
	block, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		state,
		extCommit,
		proposerAddr,
	)
	require.NoError(t, err)

	pb, err := block.ToProto()
	require.NoError(t, err)
	assert.Less(t, int64(pb.Size()), maxBytes)

	// check that the part set does not exceed the maximum block size
	partSet, err := block.MakePartSet(partSize)
	require.NoError(t, err)
	assert.EqualValues(t, partSet.ByteSize(), int64(pb.Size()))
}

func TestNodeNewNodeCustomReactors(t *testing.T) {
	config := test.ResetTestRoot("node_new_node_custom_reactors_test")
	defer os.RemoveAll(config.RootDir)
	config.RPC.GRPCListenAddress = ""

	cr := p2pmock.NewReactor()
	cr.Channels = []*conn.ChannelDescriptor{
		{
			ID:                  byte(0x31),
			Priority:            5,
			SendQueueCapacity:   100,
			RecvMessageCapacity: 100,
		},
	}
	customBlocksyncReactor := p2pmock.NewReactor()

	nodeKey, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
	require.NoError(t, err)

	n, err := NewNode(config,
		privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile()),
		nodeKey,
		proxy.DefaultClientCreator(config.ProxyApp, config.ABCI, config.DBDir()),
		DefaultGenesisDocProviderFunc(config),
		cfg.DefaultDBProvider,
		DefaultMetricsProvider(config.Instrumentation),
		log.TestingLogger(),
		CustomReactors(map[string]p2p.Reactor{"FOO": cr, "BLOCKSYNC": customBlocksyncReactor}),
	)
	require.NoError(t, err)

	err = n.Start()
	require.NoError(t, err)
	defer n.Stop() //nolint:errcheck // ignore for tests

	assert.True(t, cr.IsRunning())
	assert.Equal(t, cr, n.Switch().Reactor("FOO"))

	assert.True(t, customBlocksyncReactor.IsRunning())
	assert.Equal(t, customBlocksyncReactor, n.Switch().Reactor("BLOCKSYNC"))

	channels := n.NodeInfo().(p2p.DefaultNodeInfo).Channels
	assert.Contains(t, channels, mempl.MempoolChannel)
	assert.Contains(t, channels, cr.Channels[0].ID)
}

func state(nVals int, height int64) (sm.State, dbm.DB, []types.PrivValidator) {
	privVals := make([]types.PrivValidator, nVals)
	vals := make([]types.GenesisValidator, nVals)
	for i := 0; i < nVals; i++ {
		privVal := types.NewMockPV()
		privVals[i] = privVal
		vals[i] = types.GenesisValidator{
			Address: privVal.PrivKey.PubKey().Address(),
			PubKey:  privVal.PrivKey.PubKey(),
			Power:   1000,
			Name:    fmt.Sprintf("test%d", i),
		}
	}
	s, _ := sm.MakeGenesisState(&types.GenesisDoc{
		ChainID:    "test-chain",
		Validators: vals,
		AppHash:    nil,
	})

	// save validators to db for 2 heights
	stateDB := dbm.NewMemDB()
	stateStore := sm.NewStore(stateDB, sm.StoreOptions{
		DiscardABCIResponses: false,
	})
	if err := stateStore.Save(s); err != nil {
		panic(err)
	}

	for i := 1; i < int(height); i++ {
		s.LastBlockHeight++
		s.LastValidators = s.Validators.Copy()
		if err := stateStore.Save(s); err != nil {
			panic(err)
		}
	}
	return s, stateDB, privVals
}
