// Package abci_test checks the Rust ABCI server with the Go client and the Go
// consensus node. Build the example app first:
//
//	(cd node && cargo build --release -p nibiru-node-abci --examples)
//	NIBIRU_ABCI_KVSTORE=$PWD/node/target/release/examples/kvstore \
//	  go test ./node/crates/abci/
package abci_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abcicli "github.com/NibiruChain/nibiru/v2/bft/abci/client"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtrand "github.com/NibiruChain/nibiru/v2/bft/libs/rand"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	pc "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/crypto"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	rpchttp "github.com/NibiruChain/nibiru/v2/bft/rpc/client/http"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	cmttime "github.com/NibiruChain/nibiru/v2/bft/types/time"
)

var (
	update = flag.Bool("update", false, "rewrite testdata/messages.hex")
	seed   = flag.Uint64("seed", 1, "seed of the random messages")
)

// app is a running Rust kvstore.
type app struct {
	cmd   *exec.Cmd
	stdin io.Closer
}

// startApp runs the Rust kvstore on the state in dir until the test ends or it
// is stopped.
func startApp(t testing.TB, addr, dir string, options ...string) *app {
	t.Helper()
	binary := os.Getenv("NIBIRU_ABCI_KVSTORE")
	if binary == "" {
		t.Skip("NIBIRU_ABCI_KVSTORE is not set")
	}
	cmd := exec.Command(binary, append([]string{addr, dir}, options...)...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	a := &app{cmd, stdin}
	t.Cleanup(a.kill)
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, line, "listening")
	return a
}

func (a *app) kill() {
	_ = a.cmd.Process.Kill()
	_ = a.cmd.Wait()
}

// stop lets the app finish its disk writes and exit by itself.
func (a *app) stop(t *testing.T) {
	t.Helper()
	require.NoError(t, a.stdin.Close())
	require.NoError(t, a.cmd.Wait())
}

// addresses returns one Unix and one TCP address. Socket paths have a short
// limit, so the Unix one does not use t.TempDir.
func addresses(t testing.TB) map[string]string {
	t.Helper()
	dir, err := os.MkdirTemp("", "abci")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	port := freePort()
	return map[string]string{
		"unix": "unix://" + filepath.Join(dir, "app.sock"),
		"tcp":  fmt.Sprintf("tcp://127.0.0.1:%d", port),
	}
}

// TestBlocks drives 300 blocks over the four connections that CometBFT opens,
// with queries running throughout.
func TestBlocks(t *testing.T) {
	const blocks, txsPerBlock = 300, 20
	ctx := context.Background()
	var hashes [][]byte
	for name, addr := range addresses(t) {
		t.Run(name, func(t *testing.T) {
			startApp(t, addr, t.TempDir())
			app := proxy.NewAppConns(
				proxy.NewRemoteClientCreator(addr, "socket", true), proxy.NopMetrics())
			require.NoError(t, app.Start())
			defer func() { require.NoError(t, app.Stop()) }()

			echo, err := app.Query().Echo(ctx, "hello")
			require.NoError(t, err)
			require.Equal(t, "hello", echo.Message)

			stopQueries, queriesDone := make(chan struct{}), make(chan error, 1)
			go func() {
				var last int64
				for {
					select {
					case <-stopQueries:
						queriesDone <- nil
						return
					default:
					}
					info, err := app.Query().Info(ctx, proxy.RequestInfo)
					if err != nil || info.LastBlockHeight < last {
						queriesDone <- fmt.Errorf("height %v after %d: %w", info, last, err)
						return
					}
					last = info.LastBlockHeight
				}
			}()

			var checked []string
			app.Mempool().SetResponseCallback(func(req *abci.Request, res *abci.Response) {
				if tx := req.GetCheckTx(); tx != nil {
					checked = append(checked, fmt.Sprintf("%s:%d", tx.Tx, res.GetCheckTx().Code))
				}
			})
			_, err = app.Consensus().InitChain(ctx, &abci.RequestInitChain{ChainId: "rust", InitialHeight: 1})
			require.NoError(t, err)

			var hash []byte
			for h := int64(1); h <= blocks; h++ {
				var txs [][]byte
				var want []string
				for i := 0; i < txsPerBlock; i++ {
					tx, code := fmt.Sprintf("key%d=%d", i, h), 0
					if i == 7 {
						tx, code = "invalid", 2
					}
					txs = append(txs, []byte(tx))
					want = append(want, fmt.Sprintf("%s:%d", tx, code))
					_, err := app.Mempool().CheckTxAsync(ctx, &abci.RequestCheckTx{Tx: []byte(tx)})
					require.NoError(t, err)
				}
				require.NoError(t, app.Mempool().Flush(ctx))
				require.Equal(t, want, checked)
				checked = nil

				proposal, err := app.Consensus().PrepareProposal(ctx,
					&abci.RequestPrepareProposal{Txs: txs, MaxTxBytes: 1 << 20, Height: h})
				require.NoError(t, err)
				require.Equal(t, txs, proposal.Txs)
				verdict, err := app.Consensus().ProcessProposal(ctx,
					&abci.RequestProcessProposal{Txs: txs, Height: h})
				require.NoError(t, err)
				require.True(t, verdict.IsAccepted())

				block, err := app.Consensus().FinalizeBlock(ctx, &abci.RequestFinalizeBlock{
					Txs: txs, Height: h, Time: time.Unix(h, 0),
					Header: &cmtproto.Header{Height: h, ChainID: "rust"},
				})
				require.NoError(t, err)
				require.Len(t, block.TxResults, txsPerBlock)
				require.Equal(t, uint32(2), block.TxResults[7].Code)
				require.Equal(t, "key8", block.TxResults[8].Events[0].Attributes[0].Value)
				// A present zero differs from an absent wait.
				require.Equal(t, &abci.CommitWait{}, block.NextBlockCommitWait)
				require.NotEqual(t, hash, block.AppHash)
				hash = block.AppHash

				_, err = app.Consensus().Commit(ctx)
				require.NoError(t, err)
				res, err := app.Query().Query(ctx, &abci.RequestQuery{Data: []byte("key3")})
				require.NoError(t, err)
				require.Equal(t, fmt.Sprint(h), string(res.Value))
				require.Equal(t, h, res.Height)
			}
			close(stopQueries)
			require.NoError(t, <-queriesDone)

			snapshots, err := app.Snapshot().ListSnapshots(ctx, &abci.RequestListSnapshots{})
			require.NoError(t, err)
			require.NotEmpty(t, snapshots.Snapshots)
			require.Zero(t, snapshots.Snapshots[0].Height%20)
			// An app with state does not restore over it.
			offer, err := app.Snapshot().OfferSnapshot(ctx, &abci.RequestOfferSnapshot{})
			require.NoError(t, err)
			require.Equal(t, abci.ResponseOfferSnapshot_ABORT, offer.Result)
			hashes = append(hashes, hash)
		})
	}
	if len(hashes) == 2 {
		require.Equal(t, hashes[0], hashes[1])
	}
}

func TestApplicationErrorStopsTheClient(t *testing.T) {
	addr := addresses(t)["unix"]
	startApp(t, addr, t.TempDir())
	client := abcicli.NewSocketClient(addr, true)
	require.NoError(t, client.Start())
	_, err := client.Commit(context.Background(), &abci.RequestCommit{})
	require.ErrorContains(t, err, "commit without a finalized block")
	require.False(t, client.IsRunning())
}

// nodeSpec describes one consensus node, which runs as a child process: a node
// that loses its app kills its own process.
type nodeSpec struct {
	Dir, App, RPC, P2P, Peers string
	// CommitTimeout delays block 1. Later blocks come sooner only when the
	// node uses the wait that the app returns.
	CommitTimeout time.Duration
	// SyncFrom lists RPC servers to restore a snapshot from, trusting TrustHash
	// at TrustHeight.
	SyncFrom    []string
	TrustHeight int64
	TrustHash   string
}

const nodeSpecEnv = "NIBIRU_ABCI_TEST_NODE"

func TestMain(m *testing.M) {
	if spec := os.Getenv(nodeSpecEnv); spec != "" {
		if err := runNode(spec); err != nil {
			fmt.Fprintln(os.Stderr, "node failed:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func (s nodeSpec) config() *cfg.Config {
	config := cfg.TestConfig().SetRoot(s.Dir)
	config.DBBackend = "goleveldb"
	config.RPC.ListenAddress = "tcp://" + s.RPC
	config.RPC.GRPCListenAddress = ""
	config.P2P.ListenAddress = "tcp://" + s.P2P
	config.P2P.PersistentPeers = s.Peers
	config.P2P.PexReactor = false
	config.P2P.AddrBookStrict = false
	// Large blocks need time to reach the other nodes, so later rounds wait
	// longer, and the send limit of 5 MB/s is raised.
	config.Consensus.TimeoutPropose = 3 * time.Second
	config.Consensus.TimeoutProposeDelta = 500 * time.Millisecond
	config.P2P.SendRate = 200_000_000
	config.P2P.RecvRate = 200_000_000
	config.Consensus.TimeoutCommit = s.CommitTimeout
	config.Consensus.SkipTimeoutCommit = false
	config.StateSync.Enable = len(s.SyncFrom) > 0
	config.StateSync.RPCServers = s.SyncFrom
	config.StateSync.TrustHeight = s.TrustHeight
	config.StateSync.TrustHash = s.TrustHash
	config.StateSync.DiscoveryTime = 5 * time.Second
	return config
}

// runNode serves until the parent process goes away, which closes stdin.
func runNode(encoded string) error {
	var spec nodeSpec
	if err := json.Unmarshal([]byte(encoded), &spec); err != nil {
		return err
	}
	config := spec.config()
	nodeKey, err := p2p.LoadNodeKey(config.NodeKeyFile())
	if err != nil {
		return err
	}
	n, err := node.NewNode(config,
		privval.LoadFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile()), nodeKey,
		proxy.NewRemoteClientCreator(spec.App, "socket", true),
		node.DefaultGenesisDocProviderFunc(config), cfg.DefaultDBProvider,
		node.DefaultMetricsProvider(config.Instrumentation),
		// The consensus module logs what a restart has to replay.
		log.NewFilter(log.NewTMLogger(os.Stderr), log.AllowError(),
			log.AllowInfoWith("module", "consensus")))
	if err != nil {
		return err
	}
	if err := n.Start(); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		return err
	}
	return n.Stop()
}

type chainNode struct {
	nodeSpec
	appOptions []string
	rpc        *rpchttp.HTTP
	app        *app
	stdin      io.Closer
	process    *os.Process
	exited     chan struct{}
}

// lastPort starts below the range from which the system takes the ports of
// outgoing connections. One of those could hold a port that was free a moment
// ago.
var lastPort = 10_000 + rand.IntN(20_000)

func freePort() int {
	for {
		lastPort++
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", lastPort))
		if err == nil {
			_ = l.Close()
			return lastPort
		}
	}
}

// newChain writes the files for n nodes, each with its own app. The first ones
// are the validators. Votes carry extensions from extensionHeight on, or never
// when it is 0.
func newChain(t *testing.T, n, validators int, commitTimeout time.Duration, extensionHeight int64) []*chainNode {
	t.Helper()
	freeAddr := func() string {
		port := freePort()
		return fmt.Sprintf("127.0.0.1:%d", port)
	}
	genesis := types.GenesisDoc{ChainID: "rust", GenesisTime: cmttime.Now()}
	var nodes []*chainNode
	var peers []string
	for i := 0; i < n; i++ {
		c := &chainNode{nodeSpec: nodeSpec{
			Dir: t.TempDir(), App: addresses(t)["unix"], RPC: freeAddr(), P2P: freeAddr(),
			CommitTimeout: commitTimeout,
		}}
		cfg.EnsureRoot(c.Dir)
		config := c.config()
		pv := privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
		if i < validators {
			genesis.Validators = append(genesis.Validators,
				types.GenesisValidator{PubKey: pv.Key.PubKey, Power: 10})
		}
		key, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
		require.NoError(t, err)
		peers = append(peers, p2p.IDAddressString(key.ID(), c.P2P))
		c.rpc, err = rpchttp.New("http://"+c.RPC, "/websocket")
		require.NoError(t, err)
		nodes = append(nodes, c)
	}
	require.NoError(t, genesis.ValidateAndComplete())
	genesis.ConsensusParams.ABCI.VoteExtensionsEnableHeight = extensionHeight
	for i, c := range nodes {
		require.NoError(t, genesis.SaveAs(c.config().GenesisFile()))
		others := append(append([]string{}, peers[:i]...), peers[i+1:]...)
		c.Peers = strings.Join(others, ",")
	}
	return nodes
}

func (c *chainNode) appDir() string { return filepath.Join(c.Dir, "app") }

// start runs the app and the node, and waits until the node answers.
func (c *chainNode) start(t *testing.T) {
	t.Helper()
	c.app = startApp(t, c.App, c.appDir(), c.appOptions...)
	spec, err := json.Marshal(c.nodeSpec)
	require.NoError(t, err)
	logFile, err := os.OpenFile(filepath.Join(c.Dir, "node.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	defer logFile.Close()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), nodeSpecEnv+"="+string(spec))
	cmd.Stdout, cmd.Stderr = logFile, logFile
	c.stdin, err = cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	c.process, c.exited = cmd.Process, exited
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
		if t.Failed() {
			text, _ := os.ReadFile(logFile.Name())
			t.Logf("%s:\n%s", logFile.Name(), text[max(0, len(text)-3000):])
		}
	})
	require.Eventually(t, func() bool {
		_, err := c.rpc.Status(context.Background())
		return err == nil
	}, time.Minute, 20*time.Millisecond, "the node does not answer")
}

// stop ends the node first and then its app, both cleanly.
func (c *chainNode) stop(t *testing.T) {
	t.Helper()
	require.NoError(t, c.stdin.Close())
	select {
	case <-c.exited:
	case <-time.After(30 * time.Second):
		t.Fatal("the node does not stop")
	}
	c.app.stop(t)
}

// loseApp kills the app and waits for the node to stop itself.
func (c *chainNode) loseApp(t *testing.T) {
	t.Helper()
	c.app.kill()
	select {
	case <-c.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the node runs without its app")
	}
}

// forgetState makes the next start use an empty app.
func (c *chainNode) forgetState(t *testing.T) {
	t.Helper()
	require.NoError(t, os.RemoveAll(c.appDir()))
}

func (c *chainNode) height(t *testing.T) int64 {
	t.Helper()
	status, err := c.rpc.Status(context.Background())
	require.NoError(t, err)
	return status.SyncInfo.LatestBlockHeight
}

func (c *chainNode) waitFor(t *testing.T, height int64) {
	t.Helper()
	// A busy machine makes blocks slowly, so only a minute without one fails.
	last, since := c.height(t), time.Now()
	for last < height {
		time.Sleep(10 * time.Millisecond)
		if now := c.height(t); now > last {
			last, since = now, time.Now()
		} else if time.Since(since) > time.Minute {
			t.Fatalf("no block for a minute at height %d, want %d", last, height)
		}
	}
}

func (c *chainNode) send(t *testing.T, tx string) {
	t.Helper()
	res, err := c.rpc.BroadcastTxSync(context.Background(), types.Tx(tx))
	require.NoError(t, err)
	require.Zero(t, res.Code)
}

func (c *chainNode) requireValue(t *testing.T, key, value string) {
	t.Helper()
	res, err := c.rpc.ABCIQuery(context.Background(), "", []byte(key))
	require.NoError(t, err)
	require.Equal(t, value, string(res.Response.Value))
}

// TestConsensusNode runs real consensus on the Rust app, starting with a 5 MB
// block. It then kills the app twice: the node replays every block into an
// empty one, and goes on with one that kept its state.
func TestConsensusNode(t *testing.T) {
	n := newChain(t, 1, 1, 10*time.Second, 0)[0]
	n.start(t)
	// Block 1 waits for the commit timeout, so these all land in it.
	big := strings.Repeat("x", 50_000)
	for i := 0; i < 110; i++ {
		n.send(t, fmt.Sprintf("big%d=%s", i, big))
	}
	n.waitFor(t, 1)
	first := int64(1)
	block, err := n.rpc.Block(context.Background(), &first)
	require.NoError(t, err)
	size := 0
	for _, tx := range block.Block.Txs {
		size += len(tx)
	}
	require.Greater(t, size, 5_000_000)

	for i := 0; i < 200; i++ {
		n.send(t, fmt.Sprintf("key%d=value%d", i, i))
		if i%10 == 0 {
			n.waitFor(t, n.height(t)+1)
		}
	}
	n.waitFor(t, 200)

	// The URI form of a query can put any bytes in the path.
	res, err := http.Get("http://" + n.RPC + "/abci_query?path=0xff")
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "not UTF-8")
	n.waitFor(t, n.height(t)+5)

	for _, forget := range []bool{true, false} {
		stopped := n.height(t)
		n.loseApp(t)
		if forget {
			n.forgetState(t)
		}
		n.start(t)
		require.GreaterOrEqual(t, n.height(t), stopped)
		n.requireValue(t, "big109", big)
		n.requireValue(t, "key199", "value199")
		n.waitFor(t, stopped+20)
	}
}

// TestCleanRestart stops the node and then an app that syncs its blocks in the
// background, and starts both again. The app must still have its last block, and
// the chain goes on with the same hashes.
func TestCleanRestart(t *testing.T) {
	ctx := context.Background()
	n := newChain(t, 1, 1, time.Second, 0)[0]
	n.appOptions = []string{"background-sync"}
	n.start(t)
	n.waitFor(t, 1)
	for i := 0; i < 3; i++ {
		n.send(t, fmt.Sprintf("key%d=value%d", i, i))
		n.waitFor(t, n.height(t)+3)
		n.stop(t)
		n.start(t)
		n.requireValue(t, fmt.Sprintf("key%d", i), fmt.Sprintf("value%d", i))
		n.waitFor(t, n.height(t)+3)
	}

	last := n.height(t)
	for h := int64(1); h < last; h++ {
		results, err := n.rpc.BlockResults(ctx, &h)
		require.NoError(t, err)
		next := h + 1
		block, err := n.rpc.Block(ctx, &next)
		require.NoError(t, err)
		require.Equal(t, results.AppHash, []byte(block.Block.AppHash), "height %d", h)
	}

	// The node logs the heights that it finds at each start.
	text, err := os.ReadFile(filepath.Join(n.Dir, "node.log"))
	require.NoError(t, err)
	starts := regexp.MustCompile(`ABCI Replay Blocks .*appHeight=(\d+) .*stateHeight=(\d+)`).
		FindAllStringSubmatch(string(text), -1)
	require.Len(t, starts, 4)
	for _, start := range starts {
		app, err := strconv.Atoi(start[1])
		require.NoError(t, err)
		state, err := strconv.Atoi(start[2])
		require.NoError(t, err)
		require.GreaterOrEqual(t, app, state, "a clean stop lost a block")
	}
}

// TestFourValidators gives each validator its own app, replaces one app with an
// empty one while the others go on, and compares the app hashes at each of 200
// heights. Votes carry extensions, which each block's first transaction counts.
func TestFourValidators(t *testing.T) {
	ctx := context.Background()
	nodes := newChain(t, 4, 4, 5*time.Second, 1)
	for _, n := range nodes {
		n.start(t)
	}
	sent := 0
	// send spreads transactions over the given nodes and over several blocks.
	send := func(to []*chainNode, count int) {
		for i := 0; i < count; i++ {
			to[i%len(to)].send(t, fmt.Sprintf("key%d=value%d", sent, sent))
			sent++
			if i%10 == 9 {
				to[0].waitFor(t, to[0].height(t)+1)
			}
		}
	}
	send(nodes, 100)
	for _, n := range nodes {
		n.waitFor(t, 20)
	}

	lost, others := nodes[3], nodes[:3]
	lost.loseApp(t)
	lost.forgetState(t)
	before := others[0].height(t)
	send(others, 50)
	others[0].waitFor(t, before+5)
	lost.start(t)
	send(nodes, 50)

	last := max(200, others[0].height(t)+10)
	for _, n := range nodes {
		n.waitFor(t, last)
		n.requireValue(t, "key199", "value199")
	}
	var previous []byte
	counts, extraRounds := map[string]int{}, 0
	for h := int64(1); h <= last; h++ {
		want, err := nodes[0].rpc.BlockResults(ctx, &h)
		require.NoError(t, err)
		require.Len(t, want.AppHash, 32)
		require.NotEqual(t, previous, want.AppHash)
		previous = want.AppHash
		if h > 1 {
			block, err := nodes[0].rpc.Block(ctx, &h)
			require.NoError(t, err)
			count, ok := strings.CutPrefix(string(block.Block.Txs[0]), fmt.Sprintf("extensions=%d/", h-1))
			require.True(t, ok, "height %d: %s", h, block.Block.Txs[0])
			counts[count]++
			if block.Block.LastCommit.Round > 0 {
				extraRounds++
			}
		}
		for i, n := range nodes[1:] {
			got, err := n.rpc.BlockResults(ctx, &h)
			require.NoError(t, err)
			require.Equal(t, want.AppHash, got.AppHash, "height %d, node %d", h, i+1)
		}
	}
	t.Logf("equal app hashes on four nodes at heights 1 to %d; blocks by number of extensions: %v; %d needed another round", last, counts, extraRounds)
	require.Positive(t, counts["4"], "no block saw all four extensions")
	require.Equal(t, int(last-1), counts["3"]+counts["4"], "a block needs three of four votes")
}

// TestStateSync restores a new node from a snapshot of two running validators
// and lets it follow them.
func TestStateSync(t *testing.T) {
	ctx := context.Background()
	nodes := newChain(t, 3, 2, 5*time.Second, 0)
	validators, fresh := nodes[:2], nodes[2]
	for _, n := range validators {
		n.start(t)
	}
	// Random data does not compress, so the snapshot has more than one chunk.
	big := map[string]string{}
	for i := 0; i < 170; i++ {
		value := base64.RawStdEncoding.EncodeToString(cmtrand.Bytes(75_000))
		big[fmt.Sprintf("big%d", i)] = value
		validators[i%2].send(t, fmt.Sprintf("big%d=%s", i, value))
	}
	// Each snapshot is a folder with its chunks, numbered from 0.
	secondChunks := filepath.Join(validators[0].appDir(), "snapshots", "[0-9]*", "1")
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
		found, err := filepath.Glob(secondChunks)
		require.NoError(t, err)
		if len(found) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no snapshot with two chunks at height %d", validators[0].height(t))
		}
	}

	trusted := int64(1)
	block, err := validators[0].rpc.Block(ctx, &trusted)
	require.NoError(t, err)
	fresh.TrustHeight, fresh.TrustHash = trusted, block.BlockID.Hash.String()
	fresh.SyncFrom = []string{"http://" + validators[0].RPC, "http://" + validators[1].RPC}
	fresh.start(t)
	require.Eventually(t, func() bool { return fresh.height(t) > 0 },
		2*time.Minute, 50*time.Millisecond, "nothing was restored")

	// The node has no earlier blocks, so the state came from the snapshot.
	status, err := fresh.rpc.Status(ctx)
	require.NoError(t, err)
	first := status.SyncInfo.EarliestBlockHeight
	require.Greater(t, first, int64(20))
	chunk := filepath.Join(fresh.appDir(), "snapshots", fmt.Sprint(first-1), "1")
	require.FileExists(t, chunk)
	for key, value := range big {
		fresh.requireValue(t, key, value)
	}

	for i := 0; i < 50; i++ {
		validators[i%2].send(t, fmt.Sprintf("key%d=value%d", i, i))
		if i%10 == 9 {
			validators[0].waitFor(t, validators[0].height(t)+1)
		}
	}
	last := validators[0].height(t) + 20
	validators[0].waitFor(t, last)
	fresh.waitFor(t, last)
	fresh.requireValue(t, "key49", "value49")
	for h := first; h <= last; h++ {
		want, err := validators[0].rpc.BlockResults(ctx, &h)
		require.NoError(t, err)
		got, err := fresh.rpc.BlockResults(ctx, &h)
		require.NoError(t, err)
		require.Len(t, want.AppHash, 32)
		require.Equal(t, want.AppHash, got.AppHash, "height %d", h)
	}
	t.Logf("restored height %d, then equal app hashes at heights %d to %d", first-1, first, last)
}

// BenchmarkBlocks measures the time to propose, check, run and commit a 5 MB
// block. Each one crosses the socket four times: proposed to the app, returned,
// checked and finalized. Use a release build of the app.
func BenchmarkBlocks(b *testing.B) {
	const blockBytes = 5_000_000
	ctx := context.Background()
	for _, txBytes := range []int{250, 50_000} {
		b.Run(fmt.Sprintf("tx=%dB", txBytes), func(b *testing.B) {
			addr := addresses(b)["unix"]
			startApp(b, addr, b.TempDir())
			app := proxy.NewAppConns(
				proxy.NewRemoteClientCreator(addr, "socket", true), proxy.NopMetrics())
			require.NoError(b, app.Start())
			defer func() { _ = app.Stop() }()
			txs := make([][]byte, blockBytes/txBytes)
			for i := range txs {
				txs[i] = append([]byte(fmt.Sprintf("key%d=", i)), bytes.Repeat([]byte("v"), txBytes)...)[:txBytes]
			}
			b.SetBytes(blockBytes)
			b.ResetTimer()
			for h := int64(1); h <= int64(b.N); h++ {
				proposal, err := app.Consensus().PrepareProposal(ctx,
					&abci.RequestPrepareProposal{Txs: txs, MaxTxBytes: 2 * blockBytes, Height: h})
				require.NoError(b, err)
				require.Len(b, proposal.Txs, len(txs))
				verdict, err := app.Consensus().ProcessProposal(ctx,
					&abci.RequestProcessProposal{Txs: proposal.Txs, Height: h})
				require.NoError(b, err)
				require.True(b, verdict.IsAccepted())
				block, err := app.Consensus().FinalizeBlock(ctx, &abci.RequestFinalizeBlock{
					Txs: proposal.Txs, Height: h, Header: &cmtproto.Header{Height: h},
				})
				require.NoError(b, err)
				require.Len(b, block.TxResults, len(txs))
				_, err = app.Consensus().Commit(ctx)
				require.NoError(b, err)
			}
			b.ReportMetric(float64(b.N*len(txs))/b.Elapsed().Seconds(), "tx/s")
		})
	}
}

// TestMessageVectors writes every request and response with every field set.
// The Rust test `every_field_survives_a_round_trip` must decode and encode
// them to the same bytes.
func TestMessageVectors(t *testing.T) {
	var out strings.Builder
	write := func(kind string, message interface{ Marshal() ([]byte, error) }, value any) {
		body, err := message.Marshal()
		require.NoError(t, err)
		name := reflect.TypeOf(value).Elem().Name()
		fmt.Fprintf(&out, "%s %s %s\n", kind, name, hex.EncodeToString(body))
	}
	next := int64(0)
	for _, wrapper := range (*abci.Request)(nil).XXX_OneofWrappers() {
		value := reflect.New(reflect.TypeOf(wrapper).Elem())
		fill(t, value.Elem(), &next)
		req := &abci.Request{}
		reflect.ValueOf(req).Elem().FieldByName("Value").Set(value)
		write("request", req, value.Interface())
	}
	for _, wrapper := range (*abci.Response)(nil).XXX_OneofWrappers() {
		value := reflect.New(reflect.TypeOf(wrapper).Elem())
		fill(t, value.Elem(), &next)
		res := &abci.Response{}
		reflect.ValueOf(res).Elem().FieldByName("Value").Set(value)
		write("response", res, value.Interface())
	}
	const path = "testdata/messages.hex"
	if *update {
		require.NoError(t, os.WriteFile(path, []byte(out.String()), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), out.String(), "run with -update after a proto change")
}

// TestRandomMessages compares random messages with Go: the Rust types must
// decode each one and encode it to the same bytes. Fields are often empty,
// which the vectors above never are.
func TestRandomMessages(t *testing.T) {
	const count = 20_000
	kvstore := os.Getenv("NIBIRU_ABCI_KVSTORE")
	if kvstore == "" {
		t.Skip("NIBIRU_ABCI_KVSTORE is not set")
	}
	t.Logf("%d messages from seed %d", count, *seed)
	random := rand.New(rand.NewPCG(*seed, 0))
	var lines []string
	for i := 0; i < count; i++ {
		var message interface{ Marshal() ([]byte, error) }
		kind, wrappers := "request", (*abci.Request)(nil).XXX_OneofWrappers()
		if i%2 == 0 {
			message = &abci.Request{}
		} else {
			kind, wrappers = "response", (*abci.Response)(nil).XXX_OneofWrappers()
			message = &abci.Response{}
		}
		value := reflect.New(reflect.TypeOf(wrappers[random.IntN(len(wrappers))]).Elem())
		body := reflect.New(value.Elem().Field(0).Type().Elem())
		fillRandom(t, body.Elem(), random)
		value.Elem().Field(0).Set(body)
		reflect.ValueOf(message).Elem().FieldByName("Value").Set(value)
		bz, err := message.Marshal()
		require.NoError(t, err)
		lines = append(lines, kind+" "+hex.EncodeToString(bz))
	}
	cmd := exec.Command(filepath.Join(filepath.Dir(kvstore), "roundtrip"))
	cmd.Stdin = strings.NewReader(strings.Join(lines, "\n"))
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	require.NoError(t, err)
	got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	require.Len(t, got, count)
	for i, line := range lines {
		_, want, _ := strings.Cut(line, " ")
		require.Equal(t, want, got[i], "message %d: %s", i, line)
	}
}

// fillRandom sets each field below v to a random value, or often leaves it
// empty.
func fillRandom(t *testing.T, v reflect.Value, random *rand.Rand) {
	if v.Kind() != reflect.Struct && random.IntN(3) == 0 {
		return
	}
	if _, ok := v.Interface().(time.Time); ok {
		// Go refuses to encode years outside 1 to 9999.
		seconds := random.Int64N(253402300800+62135596800) - 62135596800
		v.Set(reflect.ValueOf(time.Unix(seconds, random.Int64N(1e9)).UTC()))
		return
	}
	randomBytes := func() []byte {
		bz := make([]byte, random.IntN(200))
		for i := range bz {
			bz[i] = byte(random.Uint32())
		}
		return bz
	}
	// Small and extreme numbers have different encoded lengths.
	number := random.Uint64() >> random.IntN(64)
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillRandom(t, v.Elem(), random)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			fillRandom(t, v.Field(i), random)
		}
	case reflect.Interface:
		// The only nested oneof is the public key.
		v.Set(reflect.ValueOf([]any{
			&pc.PublicKey_Ed25519{Ed25519: randomBytes()},
			&pc.PublicKey_Secp256K1{Secp256K1: randomBytes()},
			&pc.PublicKey_Mldsa65{Mldsa65: randomBytes()},
		}[random.IntN(3)]))
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes(randomBytes())
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), random.IntN(4), 4))
		for i := 0; i < v.Len(); i++ {
			// A list holds no nil messages.
			if element := v.Index(i); element.Kind() == reflect.Pointer {
				element.Set(reflect.New(element.Type().Elem()))
				fillRandom(t, element.Elem(), random)
			} else {
				fillRandom(t, element, random)
			}
		}
	case reflect.String:
		v.SetString(strings.ToValidUTF8(string(randomBytes()), "\u00e9\U0001f600"))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int32, reflect.Int64:
		value := int64(number)
		if random.IntN(2) == 0 {
			value = -value
		}
		if v.Kind() == reflect.Int32 {
			value = int64(int32(value))
		}
		v.SetInt(value)
	case reflect.Uint32:
		v.SetUint(uint64(uint32(number)))
	case reflect.Uint64:
		v.SetUint(number)
	default:
		t.Fatalf("no value for %s", v.Type())
	}
}

// fill sets every field below v to a value that is not its default.
func fill(t *testing.T, v reflect.Value, next *int64) {
	*next++
	switch v.Interface().(type) {
	case time.Time:
		v.Set(reflect.ValueOf(time.Unix(1_700_000_000+*next, *next).UTC()))
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, v.Elem(), next)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			fill(t, v.Field(i), next)
		}
	case reflect.Interface:
		// The only nested oneof is the public key.
		v.Set(reflect.ValueOf(&pc.PublicKey_Ed25519{Ed25519: bytes.Repeat([]byte{7}, 32)}))
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes(binary.BigEndian.AppendUint64(nil, uint64(*next)))
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		fill(t, v.Index(0), next)
		fill(t, v.Index(1), next)
	case reflect.String:
		v.SetString(fmt.Sprintf("text%d", *next))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int32: // enums and vote rounds
		v.SetInt(1)
	case reflect.Int64:
		v.SetInt(-*next)
	case reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(*next))
	default:
		t.Fatalf("no value for %s", v.Type())
	}
}
