// Command gobench is both ends of a block sync with Go's reactor.
//
//	gobench serve GENESIS BLOCKS TXS TXBYTES VALIDATORS PEERS
//
// makes a chain, writes its genesis file, serves the chain from PEERS switches,
// prints their addresses in one line, and exits when standard input closes.
//
//	gobench sync GENESIS HEIGHT ADDR...
//
// fetches the blocks up to HEIGHT and prints the seconds it took.
package main

import (
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"time"

	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/blocksync"
	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/merkle"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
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

func number(text string) int {
	n, err := strconv.Atoi(text)
	check(err)
	return n
}

func main() {
	switch args := os.Args[1:]; {
	case len(args) == 7 && args[0] == "serve":
		serve(args[1], number(args[2]), number(args[3]), number(args[4]), number(args[5]), number(args[6]))
	case len(args) >= 4 && args[0] == "sync":
		sync(args[1], int64(number(args[2])), args[3:])
	default:
		log.Fatal("usage: gobench serve|sync ..., see main.go")
	}
}

// node is what block sync needs of one.
type node struct {
	state  sm.State
	exec   *sm.BlockExecutor
	blocks *store.BlockStore
}

func newNode(genesis *types.GenesisDoc, blockDB, stateDB dbm.DB) node {
	states := sm.NewStore(stateDB, sm.StoreOptions{})
	state, err := states.LoadFromDBOrGenesisDoc(genesis)
	check(err)
	// The handshake does this after InitChain.
	state.LastResultsHash = merkle.HashFromByteSlices(nil)
	check(states.Save(state))
	app := proxy.NewAppConns(proxy.NewLocalClientCreator(abci.NewBaseApplication()), proxy.NopMetrics())
	check(app.Start())
	blocks := store.NewBlockStore(blockDB)
	exec := sm.NewBlockExecutor(states, cmtlog.NewNopLogger(), app.Consensus(),
		&mempool.NopMempool{}, sm.EmptyEvidencePool{}, blocks)
	return node{state, exec, blocks}
}

func (n node) connect(blockSync bool) (*p2p.Switch, *p2p.NetAddress) {
	key := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	addr := p2p.NewNetAddress(key.ID(), free.Addr())
	check(free.Close())
	cfg := config.DefaultP2PConfig()
	cfg.AllowDuplicateIP = true
	conn := p2p.MConnConfig(cfg)
	conn.SendRate, conn.RecvRate = 0, 0
	info := p2p.DefaultNodeInfo{
		ProtocolVersion: p2p.NewProtocolVersion(version.P2PProtocol, version.BlockProtocol, 0),
		DefaultNodeID:   key.ID(),
		ListenAddr:      addr.DialString(),
		Network:         n.state.ChainID,
		Version:         "1.2.3",
		Channels:        []byte{blocksync.BlocksyncChannel},
		Moniker:         "gobench",
		Other:           p2p.DefaultNodeInfoOther{TxIndex: "off", RPCAddress: "tcp://127.0.0.1:26657"},
	}
	transport := p2p.NewMultiplexTransport(info, *key, conn)
	sw := p2p.NewSwitch(cfg, transport)
	sw.SetNodeInfo(info)
	sw.SetNodeKey(key)
	sw.AddReactor("BLOCKSYNC", blocksync.NewReactor(n.state.Copy(), n.exec, n.blocks, blockSync, blocksync.NopMetrics(), 0))
	check(transport.Listen(*addr))
	check(sw.Start())
	return sw, addr
}

func serve(genesisFile string, blocks, txs, txBytes, validators, peers int) {
	genesis := &types.GenesisDoc{
		ChainID:         "bft-bench",
		GenesisTime:     time.Unix(1_700_000_000, 0).UTC(),
		InitialHeight:   1,
		ConsensusParams: types.DefaultConsensusParams(),
	}
	signers := map[string]types.PrivValidator{}
	for range validators {
		signer := types.NewMockPV()
		pub := signer.PrivKey.PubKey()
		signers[pub.Address().String()] = signer
		genesis.Validators = append(genesis.Validators, types.GenesisValidator{
			Address: pub.Address(), PubKey: pub, Power: 10,
		})
	}
	check(genesis.ValidateAndComplete())
	check(genesis.SaveAs(genesisFile))
	n := newNode(genesis, dbm.NewMemDB(), dbm.NewMemDB())

	last := &types.Commit{}
	for height := int64(1); height <= int64(blocks); height++ {
		data := make([]types.Tx, txs)
		for i := range data {
			data[i] = make([]byte, txBytes)
			_, err := rand.Read(data[i])
			check(err)
		}
		block, err := n.state.MakeBlock(height, data, last, nil, n.state.Validators.GetProposer().Address)
		check(err)
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		check(err)
		id := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
		at := genesis.GenesisTime.Add(time.Duration(height) * time.Second)
		last = &types.Commit{Height: height, BlockID: id}
		for i, val := range n.state.Validators.Validators {
			vote, err := types.MakeVote(signers[val.Address.String()], genesis.ChainID, int32(i), height, 0,
				cmtproto.PrecommitType, id, at)
			check(err)
			last.Signatures = append(last.Signatures, vote.CommitSig())
		}
		n.state, err = n.exec.ApplyVerifiedBlock(n.state, id, block)
		check(err)
		n.blocks.SaveBlock(block, parts, last)
	}
	for range peers {
		_, addr := n.connect(false)
		fmt.Print(addr, " ")
	}
	fmt.Println()
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func sync(genesisFile string, height int64, peers []string) {
	genesis, err := types.GenesisDocFromFile(genesisFile)
	check(err)
	dir, err := os.MkdirTemp("", "gobench")
	check(err)
	defer os.RemoveAll(dir)
	blockDB, err := dbm.NewGoLevelDB("blockstore", dir)
	check(err)
	stateDB, err := dbm.NewGoLevelDB("state", dir)
	check(err)
	n := newNode(genesis, blockDB, stateDB)

	started := time.Now()
	sw, _ := n.connect(true)
	for _, peer := range peers {
		addr, err := p2p.NewNetAddressString(peer)
		check(err)
		check(sw.DialPeerWithAddress(addr))
	}
	for n.blocks.Height() < height {
		time.Sleep(time.Millisecond)
	}
	fmt.Printf("%.3f\n", time.Since(started).Seconds())
}
