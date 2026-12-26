package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"time"

	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/rpc/core"
	rpcserver "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	blockkv "github.com/NibiruChain/nibiru/v2/bft/state/indexer/block/kv"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// Node holds the stores and indexes of a Nibiru node without consensus. It
// commits generated blocks and answers searches with the node's own handlers.
type Node struct {
	chain Chain
	val   types.MockPV
	state sm.State

	dbs      []dbm.DB
	states   sm.Store
	blocks   *store.BlockStore
	txs      *kv.TxIndex
	blockIdx *blockkv.BlockerIndexer
	events   *eventsearch.Store
	bus      *types.EventBus
	Reads    *Reads // reads of the three search indexes

	lastCommit *types.Commit
	pending    *committed // newest block, stored but not yet indexed
	silent     bool       // commit without telling subscribers
}

type committed struct {
	block    *types.Block
	id       types.BlockID
	response *abci.ResponseFinalizeBlock
}

// OpenNode opens or creates the stores in dir. An empty dir keeps everything in
// memory.
func OpenNode(chain Chain, backend, dir string) (*Node, error) {
	n := &Node{
		chain: chain,
		val:   types.NewMockPVWithParams(ed25519.GenPrivKeyFromSecret([]byte("search bench validator")), false, false),
		Reads: new(Reads),
		bus:   types.NewEventBus(),
	}
	open := func(name string) (dbm.DB, error) {
		if dir == "" {
			backend = string(dbm.MemDBBackend)
		}
		db, err := dbm.NewDB(name, dbm.BackendType(backend), filepath.Join(dir, "data"))
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", name, err)
		}
		n.dbs = append(n.dbs, db)
		return db, nil
	}
	// The tables of a node: consensus history, then the search indexes.
	dbs := make(map[string]dbm.DB)
	for _, name := range []string{"state", "blockstore", "tx_index", "event_search_v1"} {
		db, err := open(name)
		if err != nil {
			return nil, errors.Join(err, n.Close())
		}
		if name == "tx_index" || name == "event_search_v1" {
			db = countingDB{db, n.Reads}
		}
		dbs[name] = unsyncedDB{db}
	}
	n.states = sm.NewStore(dbs["state"], sm.StoreOptions{})
	n.blocks = store.NewBlockStore(dbs["blockstore"])
	n.txs = kv.NewTxIndex(dbs["tx_index"])
	n.blockIdx = blockkv.New(dbm.NewPrefixDB(dbs["tx_index"], []byte("block_events")))
	n.events = eventsearch.New(dbs["event_search_v1"])

	genesis := &types.GenesisDoc{
		ChainID: chain.ID, GenesisTime: genesisTime,
		ConsensusParams: types.DefaultConsensusParams(),
		Validators:      []types.GenesisValidator{{PubKey: n.val.PrivKey.PubKey(), Power: 10}},
	}
	state, err := n.states.LoadFromDBOrGenesisDoc(genesis)
	if err != nil {
		return nil, errors.Join(err, n.Close())
	}
	n.state = state
	n.lastCommit = &types.Commit{}
	if height := n.blocks.Height(); height > 0 {
		n.lastCommit = n.blocks.LoadSeenCommit(height)
		block := n.blocks.LoadBlock(height)
		response, err := n.states.LoadFinalizeBlockResponse(height)
		if err != nil {
			return nil, errors.Join(err, n.Close())
		}
		n.pending = &committed{block, n.lastCommit.BlockID, response}
	}
	return n, n.bus.Start()
}

func (n *Node) Close() error {
	var errs []error
	if n.bus.IsRunning() {
		errs = append(errs, n.bus.Stop())
	}
	for _, db := range n.dbs {
		errs = append(errs, db.Close())
	}
	return errors.Join(errs...)
}

// Indexed is the newest searchable height. One more block is stored, since the
// search service publishes a block only after seeing its successor.
func (n *Node) Indexed() int64 { return max(0, n.blocks.Height()-1) }

// Commit appends the next generated block and indexes the one before it.
func (n *Node) Commit() error {
	height := n.blocks.Height() + 1
	txs, response := n.chain.Body(height)
	block := types.MakeBlock(height, txs, n.lastCommit, nil)
	block.Populate(
		n.state.Version.Consensus, n.state.ChainID, blockTime(height), n.state.LastBlockID,
		n.state.Validators.Hash(), n.state.NextValidators.Hash(), n.state.ConsensusParams.Hash(),
		n.state.AppHash, n.state.LastResultsHash, n.val.PrivKey.PubKey().Address(),
	)
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	if err != nil {
		return err
	}
	id := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
	vote, err := types.MakeVote(n.val, n.chain.ID, 0, height, 0, cmtproto.PrecommitType, id, blockTime(height+1))
	if err != nil {
		return err
	}
	seen := &types.Commit{Height: height, BlockID: id, Signatures: []types.CommitSig{vote.CommitSig()}}
	n.blocks.SaveBlock(block, parts, seen)
	if err := n.states.SaveFinalizeBlockResponse(height, response); err != nil {
		return err
	}
	n.state.LastBlockHeight, n.state.LastBlockID, n.state.LastBlockTime = height, id, block.Time
	n.state.LastValidators = n.state.Validators
	n.state.AppHash, n.state.LastResultsHash = response.AppHash, sm.TxResultsHash(response.TxResults)
	if err := n.states.Save(n.state); err != nil {
		return err
	}
	n.lastCommit = seen

	if n.pending != nil {
		if err := n.index(*n.pending); err != nil {
			return err
		}
	}
	n.pending = &committed{block, id, response}
	if n.silent {
		return nil
	}
	return n.bus.PublishEventNewBlock(types.EventDataNewBlock{Block: block, BlockID: id, ResultFinalizeBlock: *response})
}

// Publish sends subscribers a stored block again.
func (n *Node) Publish(height int64) error {
	block, meta := n.blocks.LoadBlock(height), n.blocks.LoadBlockMeta(height)
	response, err := n.states.LoadFinalizeBlockResponse(height)
	if err != nil {
		return err
	}
	return n.bus.PublishEventNewBlock(types.EventDataNewBlock{Block: block, BlockID: meta.BlockID, ResultFinalizeBlock: *response})
}

// index writes a block the way txindex.IndexerService and the event search
// worker do.
func (n *Node) index(c committed) error {
	height := c.block.Height
	if err := n.blockIdx.Index(types.EventDataNewBlockEvents{
		Height: height, Time: c.block.Time, Events: c.response.Events, NumTxs: int64(len(c.block.Txs)),
	}); err != nil {
		return err
	}
	batch := txindex.NewBatch(int64(len(c.block.Txs)))
	for i, tx := range c.block.Txs {
		if err := batch.Add(&abci.TxResult{Height: height, Index: uint32(i), Tx: tx, Result: *c.response.TxResults[i]}); err != nil {
			return err
		}
	}
	if err := n.txs.AddBatch(batch); err != nil {
		return err
	}
	return n.events.IndexBlock(height, c.block, c.response)
}

type bench struct {
	node p2p.NodeInfo
}

func (b bench) Listeners() []string    { return nil }
func (b bench) IsListening() bool      { return true }
func (b bench) NodeInfo() p2p.NodeInfo { return b.node }
func (b bench) WaitSync() bool         { return false }

// routes are the ones a search service or its clients call.
var routes = []string{
	"health", "status", "genesis", "block", "block_by_hash", "block_results", "blockchain", "commit", "header",
	"header_by_hash", "tx", "tx_search", "event_search", "block_search", "validators",
	"subscribe", "unsubscribe", "unsubscribe_all",
}

// Handler serves the node's RPC routes, plus /bench/reads for index counters.
func (n *Node) Handler() (http.Handler, error) {
	config := cfg.DefaultRPCConfig()
	transport := bench{p2p.DefaultNodeInfo{Network: n.chain.ID, Moniker: "search-bench", Other: p2p.DefaultNodeInfoOther{TxIndex: "on"}}}
	genesis := &types.GenesisDoc{ChainID: n.chain.ID, GenesisTime: genesisTime}
	if err := genesis.ValidateAndComplete(); err != nil {
		return nil, err
	}
	env := &core.Environment{
		StateStore: n.states, BlockStore: n.blocks,
		ConsensusReactor: transport, P2PTransport: transport,
		PubKey: n.val.PrivKey.PubKey(), GenDoc: genesis,
		TxIndexer: n.txs, EventIndex: n.events, BlockIndexer: n.blockIdx,
		EventBus: n.bus, Logger: log.NewNopLogger(), Config: *config,
	}
	all, served := env.GetRoutes(), make(core.RoutesMap)
	for _, name := range routes {
		served[name] = all[name]
	}
	rpc := http.NewServeMux()
	rpcserver.RegisterRPCFuncs(rpc, served, log.NewNopLogger())
	ws := rpcserver.NewWebsocketManager(served, rpcserver.OnDisconnect(func(addr string) {
		_ = n.bus.UnsubscribeAll(context.Background(), addr)
	}))
	ws.SetLogger(log.NewNopLogger())

	mux := http.NewServeMux()
	mux.Handle("/", rpc)
	mux.HandleFunc("/websocket", ws.WebsocketHandler)
	mux.HandleFunc("/bench/reads", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(n.Reads.Snapshot())
	})
	return mux, nil
}

// Serve answers requests on addr until ctx ends. A positive interval commits a
// new block each time it passes.
func (n *Node) Serve(ctx context.Context, listener net.Listener, interval time.Duration) error {
	handler, err := n.Handler()
	if err != nil {
		return err
	}
	config := rpcserver.DefaultConfig()
	config.WriteTimeout = 5 * time.Minute // a broad search must finish to be measured
	failed := make(chan error, 2)
	go func() { failed <- rpcserver.Serve(listener, handler, log.NewNopLogger(), config) }()
	defer listener.Close()
	if interval > 0 {
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := n.Commit(); err != nil {
						failed <- err
						return
					}
				}
			}
		}()
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-failed:
		return err
	}
}
