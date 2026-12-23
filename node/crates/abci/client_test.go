// Package abci_test checks the Rust ABCI server with the Go client and the Go
// consensus node. Build the example app first:
//
//	(cd node && cargo build --example kvstore)
//	NIBIRU_ABCI_KVSTORE=$PWD/node/target/debug/examples/kvstore \
//	  go test ./node/crates/abci/
package abci_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abcicli "github.com/NibiruChain/nibiru/v2/bft/abci/client"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtnet "github.com/NibiruChain/nibiru/v2/bft/libs/net"
	mempl "github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	pc "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/crypto"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	cmttime "github.com/NibiruChain/nibiru/v2/bft/types/time"
)

var update = flag.Bool("update", false, "rewrite testdata/messages.hex")

// startApp runs the Rust kvstore until the test ends or stop is called.
func startApp(t *testing.T, addr string) (stop func()) {
	t.Helper()
	binary := os.Getenv("NIBIRU_ABCI_KVSTORE")
	if binary == "" {
		t.Skip("NIBIRU_ABCI_KVSTORE is not set")
	}
	cmd := exec.Command(binary, addr)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	stop = func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	t.Cleanup(stop)
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Contains(t, line, "listening")
	return stop
}

// addresses returns one Unix and one TCP address. Socket paths have a short
// limit, so the Unix one does not use t.TempDir.
func addresses(t *testing.T) map[string]string {
	t.Helper()
	dir, err := os.MkdirTemp("", "abci")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	port, err := cmtnet.GetFreePort()
	require.NoError(t, err)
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
			startApp(t, addr)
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
			require.Empty(t, snapshots.Snapshots)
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
	startApp(t, addr)
	client := abcicli.NewSocketClient(addr, true)
	require.NoError(t, client.Start())
	_, err := client.Commit(context.Background(), &abci.RequestCommit{})
	require.ErrorContains(t, err, "commit without a finalized block")
	require.False(t, client.IsRunning())
}

// startNode runs a one-validator chain in dir against the app at addr. Its
// local commit timeout is 5 seconds, which delays block 1. Later blocks come
// quickly only when the node uses the wait that the app returns.
func startNode(t *testing.T, dir, addr string) *node.Node {
	t.Helper()
	config := cfg.TestConfig().SetRoot(dir)
	config.DBBackend = "goleveldb"
	config.RPC.ListenAddress = ""
	config.P2P.ListenAddress = "tcp://127.0.0.1:0"
	// A stopped node leaves this index open, so it could not start again here.
	config.TxIndex.Indexer = "null"
	config.Consensus.TimeoutCommit = 5 * time.Second
	config.Consensus.SkipTimeoutCommit = false
	cfg.EnsureRoot(dir)

	pv := privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
	if _, err := os.Stat(config.GenesisFile()); os.IsNotExist(err) {
		genesis := types.GenesisDoc{
			ChainID:     "rust",
			GenesisTime: cmttime.Now(),
			Validators:  []types.GenesisValidator{{PubKey: pv.Key.PubKey, Power: 10}},
		}
		require.NoError(t, genesis.ValidateAndComplete())
		require.NoError(t, genesis.SaveAs(config.GenesisFile()))
	}
	nodeKey, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
	require.NoError(t, err)
	n, err := node.NewNode(config, pv, nodeKey,
		proxy.NewRemoteClientCreator(addr, "socket", true),
		node.DefaultGenesisDocProviderFunc(config), cfg.DefaultDBProvider,
		node.DefaultMetricsProvider(config.Instrumentation), log.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, n.Start())
	return n
}

func stopNode(t *testing.T, n *node.Node) {
	t.Helper()
	require.NoError(t, n.Stop())
	n.Wait()
	// The node leaves these connections open, and kills its own process when
	// the app then goes away.
	require.NoError(t, n.ProxyApp().Stop())
}

func waitForHeight(t *testing.T, n *node.Node, height int64) {
	t.Helper()
	require.Eventually(t, func() bool { return n.BlockStore().Height() >= height },
		50*time.Second, 5*time.Millisecond, "stuck at height %d", n.BlockStore().Height())
}

// TestConsensusNode runs real consensus on the Rust app, then loses the app's
// state and checks that the node replays every block into a new one.
func TestConsensusNode(t *testing.T) {
	ctx := context.Background()
	dir, addr := t.TempDir(), addresses(t)["unix"]
	stopApp := startApp(t, addr)
	n := startNode(t, dir, addr)
	for i := 0; i < 200; i++ {
		tx := types.Tx(fmt.Sprintf("key%d=value%d", i, i))
		require.NoError(t, n.Mempool().CheckTx(tx, nil, mempl.TxInfo{}))
		if i%10 == 0 {
			waitForHeight(t, n, n.BlockStore().Height()+1)
		}
	}
	waitForHeight(t, n, 200)
	stopNode(t, n)
	stopApp()

	startApp(t, addr)
	n = startNode(t, dir, addr)
	defer stopNode(t, n)
	replayed := n.BlockStore().Height()
	require.GreaterOrEqual(t, replayed, int64(200))
	for _, i := range []int{0, 199} {
		res, err := n.ProxyApp().Query().Query(ctx, &abci.RequestQuery{Data: []byte(fmt.Sprintf("key%d", i))})
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("value%d", i), string(res.Value))
	}
	waitForHeight(t, n, replayed+20)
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
