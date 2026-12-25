package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	rpc "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	blockkv "github.com/NibiruChain/nibiru/v2/bft/state/indexer/block/kv"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// historyNode serves the RPC of a node that has blocks first to last, each with
// one indexed transaction, and execution results for the last block only. With
// retain set, it then prunes the blocks below that height, as a node does. The
// transaction and block indexes keep every height, because pruning skips them.
type historyNode struct {
	env    *Environment
	mux    *http.ServeMux
	hashes map[int64][]byte // block hashes
}

func historyTx(height int64) types.Tx { return types.Tx(fmt.Sprintf("tx-%d", height)) }

func newHistoryNode(t *testing.T, first, last, retain int64, discardResults bool) historyNode {
	t.Helper()
	genesis := &types.GenesisDoc{
		ChainID: "history", GenesisTime: time.Now(), InitialHeight: first,
		Validators: []types.GenesisValidator{{PubKey: ed25519.GenPrivKey().PubKey(), Power: 1}},
	}
	require.NoError(t, genesis.ValidateAndComplete())
	state, err := sm.MakeGenesisState(genesis)
	require.NoError(t, err)

	blocks := store.NewBlockStore(dbm.NewMemDB())
	stateStore := sm.NewStore(dbm.NewMemDB(), sm.StoreOptions{DiscardABCIResponses: discardResults})
	txIndex, blockIndex := kv.NewTxIndex(dbm.NewMemDB()), blockkv.New(dbm.NewMemDB())
	node := historyNode{hashes: map[int64][]byte{}}
	for h := first; h <= last; h++ {
		block, err := state.MakeBlock(h, []types.Tx{historyTx(h)}, new(types.Commit), nil, state.Validators.GetProposer().Address)
		require.NoError(t, err)
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		blocks.SaveBlock(block, parts, &types.Commit{Height: h})
		node.hashes[h] = block.Hash()
		require.NoError(t, txIndex.Index(&abci.TxResult{Height: h, Tx: historyTx(h)}))
		require.NoError(t, blockIndex.Index(types.EventDataNewBlockEvents{Height: h}))
	}
	require.NoError(t, stateStore.SaveFinalizeBlockResponse(last, &abci.ResponseFinalizeBlock{AppHash: []byte{1}}))
	if retain > 0 {
		state.LastBlockHeight, state.LastBlockTime = last, time.Now()
		_, _, err := blocks.PruneBlocks(retain, state)
		require.NoError(t, err)
	}

	node.env = &Environment{
		BlockStore: blocks, StateStore: stateStore,
		TxIndexer: txIndex, BlockIndexer: blockIndex, Logger: log.NewNopLogger(),
	}
	node.mux = http.NewServeMux()
	routes := map[string]*rpc.RPCFunc{}
	for _, name := range []string{
		"block", "block_by_hash", "block_results", "blockchain", "block_search",
		"commit", "header", "header_by_hash", "tx", "tx_search",
	} {
		routes[name] = node.env.GetRoutes()[name]
	}
	rpc.RegisterRPCFuncs(node.mux, routes, log.NewNopLogger())
	return node
}

// get sends a URI request, for example "block?height=1".
func (n historyNode) get(t *testing.T, uri string) (res rpctypes.RPCResponse, http *httptest.ResponseRecorder) {
	t.Helper()
	http = httptest.NewRecorder()
	n.mux.ServeHTTP(http, httptest.NewRequest("GET", "/"+uri, nil))
	require.NoError(t, json.Unmarshal(http.Body.Bytes(), &res), http.Body.String())
	return res, http
}

// Every confirmed gap is the same generic error. Only the text in "data" says why.
func TestMissingHistoryErrors(t *testing.T) {
	pruned := newHistoryNode(t, 1, 5, 4, false)
	discarded := newHistoryNode(t, 1, 5, 0, true)
	snapshot := newHistoryNode(t, 50, 52, 0, false) // never had a lower block
	unknown := fmt.Sprintf("0x%064X", 7)

	const below, above = "height 1 is not available, lowest height is 4",
		"height 6 must be less than or equal to the current blockchain height 5"
	for _, tc := range []struct {
		node      historyNode
		uri, data string
	}{
		{pruned, "block?height=1", below},
		{pruned, "header?height=1", below},
		{pruned, "commit?height=1", below},
		{pruned, "block_results?height=1", below},
		{pruned, "block?height=6", above},
		{pruned, "block_results?height=6", above},
		{pruned, "block_results?height=4", "could not find results for height #4"},
		{discarded, "block_results?height=5", "node is not persisting finalize block responses"},
		{snapshot, "block?height=10", "height 10 is not available, lowest height is 50"},
		{pruned, "tx?hash=" + unknown, fmt.Sprintf("tx (%064X) not found", 7)},
	} {
		t.Run(tc.uri, func(t *testing.T) {
			res, http := tc.node.get(t, tc.uri)
			require.Equal(t, &rpctypes.RPCError{Code: -32603, Message: "Internal error", Data: tc.data}, res.Error)
			require.Equal(t, 500, http.Code)
			require.Empty(t, http.Header().Get("Cache-Control"))
		})
	}
}

// These requests succeed although the node lacks what was asked for.
func TestMissingHistoryWithoutError(t *testing.T) {
	node := newHistoryNode(t, 1, 5, 4, false)
	result := func(t *testing.T, uri string) (out map[string]any, cache string) {
		res, http := node.get(t, uri)
		require.Nil(t, res.Error)
		require.Equal(t, 200, http.Code)
		require.NoError(t, json.Unmarshal(res.Result, &out))
		return out, http.Header().Get("Cache-Control")
	}

	t.Run("block_by_hash cannot tell pruned from unknown", func(t *testing.T) {
		pruned, cache := result(t, fmt.Sprintf("block_by_hash?hash=0x%X", node.hashes[1]))
		unknown, _ := result(t, fmt.Sprintf("block_by_hash?hash=0x%064X", 7))
		require.Nil(t, pruned["block"])
		require.Equal(t, unknown, pruned)
		require.Equal(t, "public, max-age=86400", cache, "the empty answer may be cached for a day")
	})
	t.Run("header_by_hash cannot tell pruned from unknown", func(t *testing.T) {
		pruned, _ := result(t, fmt.Sprintf("header_by_hash?hash=0x%X", node.hashes[1]))
		unknown, _ := result(t, fmt.Sprintf("header_by_hash?hash=0x%064X", 7))
		require.Nil(t, pruned["header"])
		require.Equal(t, unknown, pruned)
	})

	t.Run("tx leaves out the proof", func(t *testing.T) {
		pruned, _ := result(t, fmt.Sprintf("tx?hash=0x%X&prove=true", historyTx(1).Hash()))
		require.Equal(t, "1", pruned["height"])
		require.NotContains(t, pruned, "proof")
		kept, _ := result(t, fmt.Sprintf("tx?hash=0x%X&prove=true", historyTx(4).Hash()))
		require.Contains(t, kept, "proof")
	})
	t.Run("tx_search leaves out the proof", func(t *testing.T) {
		found, _ := result(t, `tx_search?query="tx.height=1"&prove=true`)
		require.Equal(t, "1", found["total_count"])
		require.NotContains(t, found["txs"].([]any)[0], "proof")
	})
	t.Run("block_search counts blocks that it leaves out", func(t *testing.T) {
		found, _ := result(t, `block_search?query="block.height>0"`)
		require.Equal(t, "5", found["total_count"])
		require.Len(t, found["blocks"], 2)
	})
	t.Run("blockchain skips the pruned heights", func(t *testing.T) {
		found, _ := result(t, "blockchain?minHeight=1&maxHeight=5")
		require.Len(t, found["block_metas"], 2)
	})
}
