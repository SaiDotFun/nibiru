// Command govalidators runs two of the three validators of a chain in this
// process, for src/go_test.rs. The third runs elsewhere. Each has the same
// power, so no block is decided without all three.
//
//	go run ./node/crates/bft-reactor/testdata/govalidators HOME
//
// It writes the genesis file, key and signer state of the third validator to
// HOME and serves its ABCI application on HOME/app.sock. Then it prints the
// peer addresses of the two, and a line "HEIGHT BLOCK_HASH PARTS_HASH" for each
// block. It stops when standard input closes.
package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	"github.com/NibiruChain/nibiru/v2/bft/abci/server"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: govalidators HOME")
	}
	if err := run(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func run(third string) error {
	home, err := os.MkdirTemp("", "govalidators")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)

	params := types.DefaultConsensusParams()
	params.ABCI.VoteExtensionsEnableHeight = 4
	genesis := &types.GenesisDoc{
		ChainID: "test-chain", GenesisTime: time.Now().UTC(), InitialHeight: 1, ConsensusParams: params,
	}
	signers := make([]*privval.FilePV, 3)
	for i := range signers {
		key, state := filepath.Join(home, fmt.Sprint("key", i)), filepath.Join(home, fmt.Sprint("state", i))
		if i == 2 {
			key, state = filepath.Join(third, "key.json"), filepath.Join(third, "state.json")
		}
		signers[i] = privval.GenFilePV(key, state)
		signers[i].Save()
		genesis.Validators = append(genesis.Validators,
			types.GenesisValidator{PubKey: signers[i].Key.PubKey, Power: 10})
	}
	if err := genesis.ValidateAndComplete(); err != nil {
		return err
	}
	if err := genesis.SaveAs(filepath.Join(third, "genesis.json")); err != nil {
		return err
	}
	app := server.NewSocketServer("unix://"+filepath.Join(third, "app.sock"), kvstore.NewInMemoryApplication())
	if err := app.Start(); err != nil {
		return err
	}
	defer func() { _ = app.Stop() }()

	var peers []string
	var first *node.Node
	for i := 0; i < 2; i++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		addr := listener.Addr().String()
		_ = listener.Close()

		config := cfg.DefaultConfig()
		config.SetRoot(filepath.Join(home, fmt.Sprint(i)))
		cfg.EnsureRoot(config.RootDir)
		config.RPC.ListenAddress = ""
		config.P2P.ListenAddress = "tcp://" + addr
		config.P2P.PersistentPeers = strings.Join(peers, ",")
		config.P2P.AllowDuplicateIP = true
		config.P2P.AddrBookStrict = false
		config.P2P.PexReactor = false
		config.TxIndex.Indexer = "null"
		config.Consensus.TimeoutCommit = 100 * time.Millisecond

		key := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
		n, err := node.NewNode(config, signers[i], key,
			proxy.NewLocalClientCreator(kvstore.NewInMemoryApplication()),
			func() (*types.GenesisDoc, error) { return genesis, nil },
			func(*cfg.DBContext) (dbm.DB, error) { return dbm.NewMemDB(), nil },
			node.DefaultMetricsProvider(config.Instrumentation), cmtlog.NewNopLogger())
		if err != nil {
			return err
		}
		if err := n.Start(); err != nil {
			return err
		}
		defer func() { _ = n.Stop() }()
		peers = append(peers, p2p.IDAddressString(key.ID(), addr))
		if first == nil {
			first = n
		}
	}
	fmt.Println(strings.Join(peers, " "))

	stdin := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stdin)
	}()
	for height := int64(1); ; {
		select {
		case <-stdin:
			return nil
		case <-time.After(20 * time.Millisecond):
		}
		for ; height <= first.BlockStore().Height(); height++ {
			id := first.BlockStore().LoadBlockMeta(height).BlockID
			fmt.Println(height, id.Hash, id.PartSetHeader.Hash)
			// The next blocks have one, two or three parts.
			tx := types.Tx(fmt.Sprintf("key%d=%s", height, strings.Repeat("x", int(height%3)*70_000+1)))
			if err := first.Mempool().CheckTx(tx, nil, mempool.TxInfo{}); err != nil {
				log.Printf("transaction at height %d: %v", height, err)
			}
		}
	}
}
