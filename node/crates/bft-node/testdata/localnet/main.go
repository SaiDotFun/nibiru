// Command localnet runs four Go validators in one process, and an ABCI socket
// application for a fifth node that is not in this process.
//
//	go run ./node/crates/bft-node/testdata/localnet HOME PORT [validator]
//	go run ./node/crates/bft-node/testdata/localnet HOME signer ADDRESS
//
// It listens on PORT and the ports after it, fewer than 20.
//
// With "validator", only three of the four run here. HOME gets the key of the
// other one, and that is all it needs to take part. Each has power 10. The
// second one here grows to 30.
//
// The homes of the Go validators are HOME/go/0 and up. They stay there, so that
// a test can read their consensus logs.
//
// It writes config.toml and genesis.json for the fifth node to HOME, then
// prints "ready RPC_ADDRESS" with the address of a validator's RPC server. It
// sends a few transactions each second and stops when standard input closes.
//
// With "signer", it is only a remote signer with the key in HOME, for the node
// that listens on ADDRESS.
package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	"github.com/NibiruChain/nibiru/v2/bft/abci/server"
	"github.com/NibiruChain/nibiru/v2/bft/blocksync"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/consensus"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	cryptoenc "github.com/NibiruChain/nibiru/v2/bft/crypto/encoding"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/statesync"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	validators = 4
	chainID    = "bft-localnet"
)

func main() {
	args := os.Args[1:]
	if len(args) == 3 && args[1] == "signer" {
		if err := sign(args[0], args[2]); err != nil {
			log.Fatal(err)
		}
		return
	}
	validator := len(args) == 3 && args[2] == "validator"
	if len(args) != 2 && !validator {
		log.Fatal("usage: localnet HOME PORT [validator], or localnet HOME signer ADDRESS")
	}
	var err error
	if nextPort, err = strconv.Atoi(args[1]); err != nil {
		log.Fatal(err)
	}
	if err := run(args[0], validator); err != nil {
		log.Fatal(err)
	}
}

func run(follower string, validator bool) error {
	genesis := &types.GenesisDoc{
		ChainID:         chainID,
		GenesisTime:     time.Now().UTC(),
		InitialHeight:   1,
		ConsensusParams: types.DefaultConsensusParams(),
	}
	keys := make([]ed25519.PrivKey, validators)
	nodeKeys := make([]*p2p.NodeKey, validators)
	addrs := make([]string, validators)
	peers := make([]string, validators)
	var err error
	for i := range keys {
		keys[i] = ed25519.GenPrivKey()
		nodeKeys[i] = &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
		if addrs[i], err = freeAddr(); err != nil {
			return err
		}
		peers[i] = p2p.IDAddressString(nodeKeys[i].ID(), addrs[i])
		genesis.Validators = append(genesis.Validators, types.GenesisValidator{
			PubKey: keys[i].PubKey(), Power: 10, Name: fmt.Sprint(i),
		})
	}
	if err := genesis.ValidateAndComplete(); err != nil {
		return err
	}
	rpc, err := freeAddr()
	if err != nil {
		return err
	}
	metrics, err := freeAddr()
	if err != nil {
		return err
	}

	logger := cmtlog.NewFilter(cmtlog.NewTMLogger(os.Stderr), cmtlog.AllowError())
	running := validators
	if validator {
		running--
	}
	peers = peers[:running]
	nodes := make([]*node.Node, running)
	for i := range nodes {
		config := nodeConfig(filepath.Join(follower, "go", fmt.Sprint(i)), addrs[i], peers)
		if i == 0 {
			config.RPC.ListenAddress = "tcp://" + rpc
			// Only one, because all nodes here share a registry.
			config.Instrumentation.Prometheus = true
			config.Instrumentation.PrometheusListenAddr = metrics
		}
		cfg.EnsureRoot(config.RootDir)
		signer := privval.NewFilePV(keys[i], config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
		signer.Save()
		nodes[i], err = node.NewNode(config, signer, nodeKeys[i],
			proxy.NewLocalClientCreator(newApp()),
			func() (*types.GenesisDoc, error) { return genesis, nil },
			func(*cfg.DBContext) (dbm.DB, error) { return dbm.NewMemDB(), nil },
			showUnused(node.DefaultMetricsProvider(config.Instrumentation)), logger.With("validator", i))
		if err != nil {
			return fmt.Errorf("validator %d: %w", i, err)
		}
		if err := nodes[i].Start(); err != nil {
			return fmt.Errorf("start validator %d: %w", i, err)
		}
		defer func() { _ = nodes[i].Stop() }()
	}

	addr, err := freeAddr()
	if err != nil {
		return err
	}
	config := nodeConfig(follower, addr, peers)
	config.Instrumentation.Prometheus = true
	if config.Instrumentation.PrometheusListenAddr, err = freeAddr(); err != nil {
		return err
	}
	config.ProxyApp = "unix://" + filepath.Join(follower, "app.sock")
	cfg.EnsureRoot(follower)
	cfg.WriteConfigFile(filepath.Join(follower, "config", "config.toml"), config)
	if err := genesis.SaveAs(config.GenesisFile()); err != nil {
		return err
	}
	if validator {
		privval.NewFilePV(keys[running], config.PrivValidatorKeyFile(), config.PrivValidatorStateFile()).Save()
	}
	app := server.NewSocketServer(config.ProxyApp, newApp())
	if err := app.Start(); err != nil {
		return err
	}
	defer func() { _ = app.Stop() }()

	fmt.Println("ready", rpc, metrics)
	stdin := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stdin)
	}()
	pub, err := cryptoenc.PubKeyToProto(keys[1].PubKey())
	if err != nil {
		return err
	}
	power := int64(10)
	for i := int64(0); ; {
		select {
		case <-stdin:
			return nil
		case <-time.After(300 * time.Millisecond):
		}
		// One block may change a validator only once, so wait until the last
		// change is in a block.
		if nodes[0].Mempool().Size() > 0 {
			continue
		}
		// Blocks of one and of several parts, and a changing validator set.
		txs := []types.Tx{types.Tx(fmt.Sprintf("key%d=%s", i, strings.Repeat("x", int(i%4)*40_000+1)))}
		if power < 30 {
			power++
			txs = append(txs, kvstore.MakeValSetChangeTx(pub, power))
		}
		for _, tx := range txs {
			if err := nodes[0].Mempool().CheckTx(tx, nil, mempool.TxInfo{}); err != nil {
				log.Printf("transaction %d: %v", i, err)
			}
		}
		i++
	}
}

func sign(home, address string) error {
	config := cfg.DefaultConfig().SetRoot(home)
	key := privval.LoadFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
	dial := privval.DialTCPFn(address, 3*time.Second, ed25519.GenPrivKey())
	endpoint := privval.NewSignerDialerEndpoint(cmtlog.NewNopLogger(), dial)
	server := privval.NewSignerServer(endpoint, chainID, key)
	if err := server.Start(); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	return server.Stop()
}

// showUnused makes the node serve two metrics that it leaves out until they have
// a value, which does not happen here.
func showUnused(provider node.MetricsProvider) node.MetricsProvider {
	return func(chainID string) (*consensus.Metrics, *p2p.Metrics, *mempool.Metrics, *state.Metrics, *proxy.Metrics, *blocksync.Metrics, *statesync.Metrics) {
		cs, peers, txs, st, app, blocks, snapshots := provider(chainID)
		cs.ValidatorMissedBlocks.With("validator_address", "none").Set(0)
		snapshots.Syncing.Set(0)
		return cs, peers, txs, st, app, blocks, snapshots
	}
}

func nodeConfig(root, addr string, peers []string) *cfg.Config {
	config := cfg.DefaultConfig()
	config.SetRoot(root)
	config.RPC.ListenAddress = ""
	config.P2P.ListenAddress = "tcp://" + addr
	var others []string
	for _, peer := range peers {
		if !strings.HasSuffix(peer, "@"+addr) {
			others = append(others, peer)
		}
	}
	config.P2P.PersistentPeers = strings.Join(others, ",")
	config.P2P.AllowDuplicateIP = true
	config.P2P.AddrBookStrict = false
	config.P2P.PexReactor = false
	config.TxIndex.Indexer = "null"
	config.Consensus.TimeoutCommit = 200 * time.Millisecond
	return config
}

// nextPort is the first port that this process has not used yet.
var nextPort int

// freeAddr returns a loopback address that nothing listens on right now, and
// never the same one twice.
func freeAddr() (string, error) {
	var err error
	for range 100 {
		var l net.Listener
		l, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", nextPort))
		nextPort++
		if err == nil {
			return l.Addr().String(), l.Close()
		}
	}
	return "", err
}
