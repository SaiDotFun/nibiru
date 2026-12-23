// Command gosync is a Go node with only the p2p switch and the block sync
// reactor, on the chain in ../../../bft/testdata/chain. The Rust tests in
// ../../src talk to it.
//
// It prints its address first. With -load it has all recorded blocks and serves
// them. Otherwise it fetches them, and prints the hash of each one and the
// application's hash once it has as many as block sync can prove. It exits when
// its standard input closes.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/blocksync"
	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/consensus"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/protoio"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/bft/version"
)

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	chain := flag.String("chain", "", "directory of the recorded chain")
	load := flag.Bool("load", false, "start with all recorded blocks")
	dial := flag.String("dial", "", "id@ip:port to dial")
	until := flag.Int64("until", 0, "height to fetch")
	flag.Parse()

	genesis, err := types.GenesisDocFromFile(filepath.Join(*chain, "genesis.json"))
	check(err)
	state, err := sm.MakeGenesisState(genesis)
	check(err)
	states := sm.NewStore(dbm.NewMemDB(), sm.StoreOptions{})
	check(states.Save(state))
	blocks := store.NewBlockStore(dbm.NewMemDB())
	app := proxy.NewAppConns(proxy.NewLocalClientCreator(kvstore.NewInMemoryApplication()), proxy.NopMetrics())
	check(app.Start())
	check(consensus.NewHandshaker(states, state, blocks, genesis).Handshake(app))
	state, err = states.Load()
	check(err)
	executor := sm.NewBlockExecutor(states, cmtlog.NewNopLogger(), app.Consensus(),
		&mempool.NopMempool{}, sm.EmptyEvidencePool{}, blocks)
	if *load {
		state = apply(filepath.Join(*chain, "blocks"), state, executor, blocks)
	}

	key := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	addr := p2p.NewNetAddress(key.ID(), free.Addr())
	check(free.Close())
	cfg := config.DefaultP2PConfig()
	cfg.AllowDuplicateIP = true
	info := p2p.DefaultNodeInfo{
		ProtocolVersion: p2p.NewProtocolVersion(version.P2PProtocol, version.BlockProtocol, 0),
		DefaultNodeID:   key.ID(),
		ListenAddr:      addr.DialString(),
		Network:         "chain",
		Version:         "1.2.3",
		Channels:        []byte{blocksync.BlocksyncChannel},
		Moniker:         "gosync",
	}
	transport := p2p.NewMultiplexTransport(info, *key, p2p.MConnConfig(cfg))
	sw := p2p.NewSwitch(cfg, transport)
	sw.SetLogger(cmtlog.NewFilter(cmtlog.NewTMLogger(os.Stderr), cmtlog.AllowError()))
	sw.SetNodeInfo(info)
	sw.SetNodeKey(key)
	sw.AddReactor("BLOCKSYNC",
		blocksync.NewReactor(state, executor, blocks, !*load, blocksync.NopMetrics(), 0))
	check(transport.Listen(*addr))
	check(sw.Start())
	fmt.Println(addr)
	if *dial != "" {
		to, err := p2p.NewNetAddressString(*dial)
		check(err)
		check(sw.DialPeerWithAddress(to))
	}
	if *until > 0 {
		report(*until, states, blocks)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	check(sw.Stop())
}

// apply runs the recorded blocks through the application.
func apply(file string, state sm.State, executor *sm.BlockExecutor, blocks *store.BlockStore) sm.State {
	data, err := os.ReadFile(file)
	check(err)
	reader := protoio.NewDelimitedReader(bytes.NewReader(data), len(data))
	for {
		var pb cmtproto.Block
		if _, err := reader.ReadMsg(&pb); err == io.EOF {
			return state
		} else {
			check(err)
		}
		var seenPB cmtproto.Commit
		_, err = reader.ReadMsg(&seenPB)
		check(err)
		_, err = reader.ReadMsg(&abci.ResponseFinalizeBlock{})
		check(err)

		block, err := types.BlockFromProto(&pb)
		check(err)
		seen, err := types.CommitFromProto(&seenPB)
		check(err)
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		check(err)
		blocks.SaveBlock(block, parts, seen)
		id := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
		state, err = executor.ApplyBlock(state, id, block)
		check(err)
	}
}

// report waits for a height, then prints what the node ended up with.
func report(height int64, states sm.Store, blocks *store.BlockStore) {
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		state, err := states.Load()
		check(err)
		if state.LastBlockHeight >= height {
			for h := int64(1); h <= height; h++ {
				fmt.Printf("%X\n", blocks.LoadBlock(h).Hash())
			}
			fmt.Printf("%X\n", state.AppHash)
			return
		}
		if time.Now().After(deadline) {
			log.Fatalf("stuck at height %d", state.LastBlockHeight)
		}
	}
}
