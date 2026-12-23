// Command record runs four Go validators in one process and saves what one of
// them logged and stored, so the Rust crates can be compared with it.
//
// Run it from the repository root:
//
//	go run ./node/crates/bft/testdata/record node/crates/bft/testdata/chain
//
// Validator 3 stops early, so its turns to propose fail and later heights need
// a second round. Validator 1 gains voting power on the way.
//
// Files:
//   - genesis.json: the genesis document.
//   - wal: the consensus log of validator 0, as Go wrote it.
//   - blocks: for each height from 1, three protobuf messages with a varint
//     length before each: Block, the Commit that validator 0 saw, and
//     ResponseFinalizeBlock.
//   - genesis_state, state: the protobuf State before the first height and
//     after the last one.
//
// Validator i has the key ed25519.GenPrivKeyFromSecret("nibiru-bft-test-i"),
// whose seed is the SHA-256 of that text.
package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/proto"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	cryptoenc "github.com/NibiruChain/nibiru/v2/bft/crypto/encoding"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/protoio"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	validators = 4
	stopAt     = 5  // height at which validator 3 leaves
	lastHeight = 16 // enough for two turns of the missing proposer
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: record OUTPUT_DIR")
	}
	if err := run(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func run(out string) error {
	home, err := os.MkdirTemp("", "bft-record")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)

	genesis := &types.GenesisDoc{
		ChainID:         "bft-record",
		GenesisTime:     time.Now().UTC().Truncate(time.Millisecond),
		InitialHeight:   1,
		ConsensusParams: types.DefaultConsensusParams(),
	}
	keys := make([]ed25519.PrivKey, validators)
	nodeKeys := make([]*p2p.NodeKey, validators)
	addrs := make([]string, validators)
	for i := range keys {
		keys[i] = ed25519.GenPrivKeyFromSecret([]byte(fmt.Sprintf("nibiru-bft-test-%d", i)))
		nodeKeys[i] = &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
		if addrs[i], err = freeAddr(); err != nil {
			return err
		}
		pub := keys[i].PubKey()
		genesis.Validators = append(genesis.Validators, types.GenesisValidator{
			Address: pub.Address(), PubKey: pub, Power: 10, Name: fmt.Sprint(i),
		})
	}
	if err := genesis.ValidateAndComplete(); err != nil {
		return err
	}

	dbs := map[string]dbm.DB{} // validator 0's databases
	nodes := make([]*node.Node, validators)
	for i := range nodes {
		config := nodeConfig(filepath.Join(home, fmt.Sprint(i)), addrs[i])
		var peers []string
		for j := range nodes {
			if j != i {
				peers = append(peers, p2p.IDAddressString(nodeKeys[j].ID(), addrs[j]))
			}
		}
		config.P2P.PersistentPeers = strings.Join(peers, ",")
		cfg.EnsureRoot(config.RootDir)
		signer := privval.NewFilePV(keys[i], config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
		signer.Save()

		keep := i == 0
		openDB := func(ctx *cfg.DBContext) (dbm.DB, error) {
			db := dbm.NewMemDB()
			if keep {
				dbs[ctx.ID] = db
			}
			return db, nil
		}
		nodes[i], err = node.NewNode(config, signer, nodeKeys[i],
			proxy.NewLocalClientCreator(kvstore.NewInMemoryApplication()),
			func() (*types.GenesisDoc, error) { return genesis, nil },
			openDB, node.DefaultMetricsProvider(config.Instrumentation), cmtlog.NewNopLogger())
		if err != nil {
			return fmt.Errorf("validator %d: %w", i, err)
		}
		if err := nodes[i].Start(); err != nil {
			return fmt.Errorf("start validator %d: %w", i, err)
		}
		if i != validators-1 {
			defer func() { _ = nodes[i].Stop() }()
		}
	}

	pub, err := cryptoenc.PubKeyToProto(keys[1].PubKey())
	if err != nil {
		return err
	}
	first := nodes[0]
	if err := waitFor(first, 2); err != nil {
		return err
	}
	txs := []types.Tx{kvstore.MakeValSetChangeTx(pub, 15)}
	for i := 0; i < 5; i++ {
		txs = append(txs, types.Tx(fmt.Sprintf("key%d=%s", i, strings.Repeat("x", 100*i+1))))
	}
	for _, tx := range txs {
		if err := first.Mempool().CheckTx(tx, nil, mempool.TxInfo{}); err != nil {
			return err
		}
	}
	if err := waitFor(first, stopAt); err != nil {
		return err
	}
	if err := nodes[validators-1].Stop(); err != nil {
		return err
	}
	if err := waitFor(first, lastHeight); err != nil {
		return err
	}
	if err := first.Stop(); err != nil {
		return err
	}
	first.Wait()
	return save(out, first, genesis, dbs["state"])
}

func nodeConfig(root, addr string) *cfg.Config {
	config := cfg.DefaultConfig()
	config.SetRoot(root)
	config.RPC.ListenAddress = ""
	config.P2P.ListenAddress = "tcp://" + addr
	config.P2P.AllowDuplicateIP = true
	config.P2P.AddrBookStrict = false
	config.P2P.PexReactor = false
	config.P2P.FlushThrottleTimeout = 5 * time.Millisecond
	config.TxIndex.Indexer = "null"
	config.Consensus.TimeoutPropose = 400 * time.Millisecond
	config.Consensus.TimeoutProposeDelta = 100 * time.Millisecond
	config.Consensus.TimeoutPrevote = 200 * time.Millisecond
	config.Consensus.TimeoutPrevoteDelta = 100 * time.Millisecond
	config.Consensus.TimeoutPrecommit = 200 * time.Millisecond
	config.Consensus.TimeoutPrecommitDelta = 100 * time.Millisecond
	config.Consensus.TimeoutCommit = 200 * time.Millisecond
	config.Consensus.PeerGossipSleepDuration = 10 * time.Millisecond
	return config
}

// freeAddr returns a loopback address that nothing listens on right now.
func freeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}

func waitFor(n *node.Node, height int64) error {
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); {
		if n.BlockStore().Height() >= height {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fmt.Errorf("stuck at height %d, waiting for %d", n.BlockStore().Height(), height)
}

func save(out string, n *node.Node, genesis *types.GenesisDoc, stateDB dbm.DB) error {
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	if err := genesis.SaveAs(filepath.Join(out, "genesis.json")); err != nil {
		return err
	}
	wal, err := os.ReadFile(n.Config().Consensus.WalFile())
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "wal"), wal, 0o644); err != nil {
		return err
	}

	genesisState, err := sm.MakeGenesisState(genesis)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "genesis_state"), genesisState.Bytes(), 0o644); err != nil {
		return err
	}
	store := sm.NewStore(stateDB, sm.StoreOptions{})
	state, err := store.Load()
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "state"), state.Bytes(), 0o644); err != nil {
		return err
	}

	var blocks []byte
	for h := int64(1); h <= state.LastBlockHeight; h++ {
		block, err := n.BlockStore().LoadBlock(h).ToProto()
		if err != nil {
			return err
		}
		commit := n.BlockStore().LoadSeenCommit(h)
		if commit == nil {
			commit = n.BlockStore().LoadBlockCommit(h)
		}
		results, err := store.LoadFinalizeBlockResponse(h)
		if err != nil {
			return fmt.Errorf("results at height %d: %w", h, err)
		}
		for _, msg := range []proto.Message{block, commit.ToProto(), results} {
			bz, err := protoio.MarshalDelimited(msg)
			if err != nil {
				return err
			}
			blocks = append(blocks, bz...)
		}
		fmt.Printf("height %d round %d txs %d hash %X\n", h, commit.Round, len(block.Data.Txs), commit.BlockID.Hash)
	}
	return os.WriteFile(filepath.Join(out, "blocks"), blocks, 0o644)
}
