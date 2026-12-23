//go:build pebbledb

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"testing"
	"time"

	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	gethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"

	cmtnet "github.com/NibiruChain/nibiru/v2/bft/libs/net"
	"github.com/NibiruChain/nibiru/v2/eth"
)

// envRunCLI makes the test binary act as the nibiru command.
const envRunCLI = "NIBIRU_TEST_RUN_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(envRunCLI) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

func cliCommand(args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), envRunCLI+"=1")
	return cmd
}

// TestEVMIndexerAcrossRestarts runs a real node with the EVM indexer on and
// restarts it on the same data.
//
// JSON-RPC finds a transaction in one of two ways. With the indexer on it reads
// only the indexer's database. With it off it searches the consensus engine's
// transaction index. This test turns the consensus index off, so a receipt can
// only come from the EVM indexer. A lookup by block and index proves less: it
// reads the block itself when the indexer has no entry.
func TestEVMIndexerAcrossRestarts(t *testing.T) {
	key, err := gethcrypto.GenerateKey()
	require.NoError(t, err)
	home := newIndexerTestHome(t, gethcrypto.PubkeyToAddress(key.PublicKey))

	node := startIndexerTestNode(t, home, true)
	first := node.sendTransfer(key)
	node.requireIndexed(first)
	node.stop()

	node = startIndexerTestNode(t, home, true)
	node.requireIndexed(first)
	second := node.sendTransfer(key)
	node.requireIndexed(second)
	node.stop()

	// The indexer must later catch up on what it missed while it was off.
	node = startIndexerTestNode(t, home, false)
	missed := node.sendTransfer(key)
	node.stop()

	// Stop it while it may still be catching up.
	startIndexerTestNode(t, home, true).stop()

	node = startIndexerTestNode(t, home, true)
	node.requireIndexed(first, second, missed)
	node.stop()
}

// newIndexerTestHome creates a one-validator chain on which addr has funds.
func newIndexerTestHome(t *testing.T, addr gethcommon.Address) string {
	t.Helper()
	home := t.TempDir()
	const chainID, keyring = "--chain-id=nibiru-localnet-0", "--keyring-backend=test"
	run := func(args ...string) {
		out, err := cliCommand(append(args, "--home="+home)...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	replaceOnce := func(name, old, replacement string) {
		file := filepath.Join(home, "config", name)
		content, err := os.ReadFile(file)
		require.NoError(t, err)
		pattern := regexp.MustCompile("(?m)" + old)
		require.Len(t, pattern.FindAll(content, -1), 1, old)
		require.NoError(t, os.WriteFile(file, pattern.ReplaceAll(content, []byte(replacement)), 0o600))
	}

	nibiAddr := eth.EthAddrToNibiruAddr(addr).String()
	run("init", "test", chainID)
	replaceOnce("genesis.json", `"root": ""`, `"root": "`+nibiAddr+`"`)
	run("keys", "add", "validator", keyring)
	run("genesis", "add-genesis-account", "validator", "1000000000unibi", keyring)
	run("genesis", "add-genesis-account", nibiAddr, "1000000000unibi")
	run("genesis", "gentx", "validator", "900000000unibi", chainID, keyring)
	run("genesis", "collect-gentxs")

	replaceOnce("config.toml", `^timeout_commit = .*$`, `timeout_commit = "25ms"`)
	replaceOnce("config.toml", `^indexer = .*$`, `indexer = "null"`)
	return home
}

type indexerTestNode struct {
	t         *testing.T
	cmd       *exec.Cmd
	log       *bytes.Buffer
	exited    chan struct{}
	client    *ethclient.Client
	indexerOn bool
}

// startIndexerTestNode returns once JSON-RPC serves a block.
func startIndexerTestNode(t *testing.T, home string, indexerOn bool) *indexerTestNode {
	t.Helper()
	addrs := make([]string, 4)
	for i := range addrs {
		port, err := cmtnet.GetFreePort()
		require.NoError(t, err)
		addrs[i] = fmt.Sprintf("127.0.0.1:%d", port)
	}

	node := &indexerTestNode{t: t, log: new(bytes.Buffer), exited: make(chan struct{}), indexerOn: indexerOn}
	node.cmd = cliCommand(
		"start", "--home="+home, "--log_format=json", "--log_level=info",
		"--p2p.laddr=tcp://"+addrs[0], "--rpc.laddr=tcp://"+addrs[1], "--rpc.pprof_laddr=",
		"--api.enable=false", "--grpc.enable=false", "--grpc-web.enable=false",
		"--json-rpc.enable=true", "--json-rpc.address="+addrs[2], "--json-rpc.ws-address="+addrs[3],
		fmt.Sprintf("--json-rpc.enable-indexer=%t", indexerOn),
	)
	node.cmd.Stdout, node.cmd.Stderr = node.log, node.log
	require.NoError(t, node.cmd.Start())
	go func() {
		_ = node.cmd.Wait()
		close(node.exited)
	}()
	t.Cleanup(func() {
		_ = node.cmd.Process.Kill()
		<-node.exited
		if t.Failed() {
			t.Logf("node log, indexer on: %t\n%s", indexerOn, node.log)
		}
	})

	var err error
	node.client, err = ethclient.Dial("http://" + addrs[2])
	require.NoError(t, err)
	t.Cleanup(node.client.Close)
	node.eventually(func(ctx context.Context) bool {
		height, err := node.client.BlockNumber(ctx)
		return err == nil && height > 0
	}, "JSON-RPC serves no block")
	return node
}

func (node *indexerTestNode) eventually(check func(context.Context) bool, msg string) {
	node.t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		ctx, cancel := context.WithTimeout(node.t.Context(), 5*time.Second)
		ok := check(ctx)
		cancel()
		if ok {
			return
		}
		select {
		case <-node.exited:
			require.FailNow(node.t, "the node exited", msg)
		case <-time.After(20 * time.Millisecond):
		}
		require.True(node.t, time.Now().Before(deadline), msg)
	}
}

// sendTransfer returns once a block contains the transfer.
func (node *indexerTestNode) sendTransfer(key *ecdsa.PrivateKey) gethcommon.Hash {
	node.t.Helper()
	ctx, cancel := context.WithTimeout(node.t.Context(), 30*time.Second)
	defer cancel()
	from := gethcrypto.PubkeyToAddress(key.PublicKey)
	chainID, err := node.client.ChainID(ctx)
	require.NoError(node.t, err)
	nonce, err := node.client.NonceAt(ctx, from, nil)
	require.NoError(node.t, err)
	gasPrice, err := node.client.SuggestGasPrice(ctx)
	require.NoError(node.t, err)

	tx, err := gethcore.SignNewTx(key, gethcore.LatestSignerForChainID(chainID), &gethcore.LegacyTx{
		Nonce: nonce, To: &gethcommon.Address{19: 0xaa}, Value: big.NewInt(1e12), Gas: params.TxGas, GasPrice: gasPrice,
	})
	require.NoError(node.t, err)
	require.NoError(node.t, node.client.SendTransaction(ctx, tx))
	node.eventually(func(ctx context.Context) bool {
		got, err := node.client.NonceAt(ctx, from, nil)
		return err == nil && got == nonce+1
	}, "no block contains the transfer")
	return tx.Hash()
}

// requireIndexed looks each transaction up by hash, then by block and index.
// The indexer adds a block only after it is committed, so the receipt can lag.
func (node *indexerTestNode) requireIndexed(hashes ...gethcommon.Hash) {
	node.t.Helper()
	for _, hash := range hashes {
		var receipt *gethcore.Receipt
		node.eventually(func(ctx context.Context) (ok bool) {
			var err error
			receipt, err = node.client.TransactionReceipt(ctx, hash)
			return err == nil
		}, "no receipt for "+hash.Hex())
		require.Equal(node.t, hash, receipt.TxHash)
		require.Equal(node.t, gethcore.ReceiptStatusSuccessful, receipt.Status)

		tx, err := node.client.TransactionInBlock(node.t.Context(), receipt.BlockHash, receipt.TransactionIndex)
		require.NoError(node.t, err)
		require.Equal(node.t, hash, tx.Hash())
	}
}

// stop ends the node as an operator would and checks that it closed cleanly.
func (node *indexerTestNode) stop() {
	node.t.Helper()
	require.NoError(node.t, node.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case <-node.exited:
	case <-time.After(30 * time.Second):
		require.FailNow(node.t, "the node did not stop")
	}
	require.Zero(node.t, node.cmd.ProcessState.ExitCode(), "exit code after SIGTERM")

	closed := 0
	for line := range bytes.Lines(node.log.Bytes()) {
		require.NotContains(node.t, string(line), "panic:")
		if !bytes.Contains(line, []byte(`"indexer":"evm"`)) {
			continue
		}
		// After a restart, the newest block can be stored before its results are.
		// The indexer logs an error for each try and retries until they are.
		if !bytes.Contains(line, []byte("could not find results for height")) {
			require.NotContains(node.t, string(line), `"level":"error"`)
		}
		if bytes.Contains(line, []byte("Closing EVMTxIndexer DB")) {
			closed++
		}
	}
	want := 0
	if node.indexerOn {
		want = 1
	}
	require.Equal(node.t, want, closed, "times the indexer closed its database")
}
