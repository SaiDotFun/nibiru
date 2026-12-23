package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	rpc "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	blockkv "github.com/NibiruChain/nibiru/v2/bft/state/indexer/block/kv"
	blocknull "github.com/NibiruChain/nibiru/v2/bft/state/indexer/block/null"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
	txnull "github.com/NibiruChain/nibiru/v2/bft/state/txindex/null"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// searchChain returns a node with indexed blocks from 1 to height, two
// transactions in each. The seed makes the transactions differ between chains.
func searchChain(t *testing.T, height int64, seed string) *Environment {
	t.Helper()
	txs, blocks := kv.NewTxIndex(dbm.NewMemDB()), blockkv.New(dbm.NewMemDB())
	events := eventsearch.New(dbm.NewMemDB())
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	stateStore := sm.NewStore(dbm.NewMemDB(), sm.StoreOptions{})
	for h := int64(1); h <= height; h++ {
		block := types.MakeBlock(h, []types.Tx{
			types.Tx(fmt.Sprintf("%s-%d-0", seed, h)), types.Tx(fmt.Sprintf("%s-%d-1", seed, h)),
		}, &types.Commit{}, nil)
		block.ProposerAddress, block.ValidatorsHash = make([]byte, 20), make([]byte, 32)
		parts, err := block.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		blockStore.SaveBlock(block, parts, &types.Commit{Height: h})

		blockEvents := []abci.Event{searchEvent("epoch", "number", fmt.Sprint(h), "mode", "EndBlock")}
		response := &abci.ResponseFinalizeBlock{Events: blockEvents, AppHash: []byte{1}}
		batch := txindex.NewBatch(2)
		for i, tx := range block.Txs {
			result := abci.ExecTxResult{
				GasUsed: h, Data: []byte{byte(i)}, Events: []abci.Event{searchEvent("message", "action", "<send>")},
			}
			response.TxResults = append(response.TxResults, &result)
			require.NoError(t, batch.Add(&abci.TxResult{Height: h, Index: uint32(i), Tx: tx, Result: result}))
		}
		require.NoError(t, txs.AddBatch(batch))
		require.NoError(t, blocks.Index(types.EventDataNewBlockEvents{Height: h, Events: blockEvents, NumTxs: 2}))
		require.NoError(t, events.IndexBlock(h, block, response))
		require.NoError(t, stateStore.SaveFinalizeBlockResponse(h, response))
	}
	validators, _ := types.RandValidatorSet(1, 10)
	require.NoError(t, stateStore.Save(sm.State{
		InitialHeight: 1, LastBlockHeight: height,
		Validators: validators, NextValidators: validators, LastValidators: validators,
		ConsensusParams: *types.DefaultConsensusParams(),
	}))
	return &Environment{
		TxIndexer: txs, BlockIndexer: blocks, EventIndex: events,
		BlockStore: blockStore, StateStore: stateStore, Logger: log.NewNopLogger(),
	}
}

func searchHandler(env *Environment) http.Handler {
	routes := map[string]*rpc.RPCFunc{}
	for _, name := range []string{"tx_search", "block_search", "event_search"} {
		routes[name] = env.GetRoutes()[name]
	}
	type coverage struct {
		Coverage []eventsearch.HeightRange `json:"coverage"`
	}
	routes["coverage"] = rpc.NewRPCFunc(func(*rpctypes.Context) (*coverage, error) {
		ranges, err := env.EventIndex.Coverage()
		return &coverage{ranges}, err
	}, "")
	mux := http.NewServeMux()
	rpc.RegisterRPCFuncs(mux, routes, log.NewNopLogger())
	return mux
}

// serveSearch starts a search service that answers from the indexes of env.
func serveSearch(t *testing.T, env *Environment) (*SearchService, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(searchHandler(env))
	t.Cleanup(server.Close)
	service, err := NewSearchService(server.URL)
	require.NoError(t, err)
	return service, server
}

func postSearch(t *testing.T, env *Environment, method, params string) string {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
	recorder := httptest.NewRecorder()
	searchHandler(env).ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body)))
	return recorder.Body.String()
}

var searchRequests = []struct{ method, params string }{
	{"tx_search", `{"query":"message.action = '<send>'","per_page":"3","order_by":"desc"}`},
	{"tx_search", `{"query":"tx.height > 2","prove":true,"page":"2","per_page":"2"}`},
	{"tx_search", `{"query":"message.action = 'absent'"}`},
	{"tx_search", `{"filter":{"min_height":"2","max_height":"4","events":[{"type":"message","attributes":[{"key":"action","eq":"<send>"}]}]}}`},
	{"tx_search", `{"query":"tx.height > 2","page":"9"}`},
	{"tx_search", `{"query":"tx.height >"}`},
	{"tx_search", `{}`},
	{"block_search", `{"query":"epoch.number >= 2","page":"1","per_page":"2","order_by":"asc"}`},
	{"block_search", `{"query":"epoch.number = 99"}`},
	{"event_search", `{"filter":{"type":"message"},"limit":"3"}`},
	{"event_search", `{"filter":{"type":"absent"}}`},
	{"event_search", `{"filter":{},"limit":"999"}`},
}

// withService returns the same node with a search service.
func withService(env *Environment, service *SearchService) *Environment {
	return &Environment{
		TxIndexer: env.TxIndexer, BlockIndexer: env.BlockIndexer, EventIndex: env.EventIndex,
		BlockStore: env.BlockStore, StateStore: env.StateStore, Logger: env.Logger, SearchService: service,
	}
}

// withoutIndexes returns the node with its own indexes turned off.
func withoutIndexes(env *Environment, service *SearchService) *Environment {
	routed := withService(env, service)
	routed.TxIndexer, routed.BlockIndexer, routed.EventIndex = &txnull.TxIndex{}, &blocknull.BlockerIndexer{}, nil
	return routed
}

func TestSearchServiceAnswers(t *testing.T) {
	plain := searchChain(t, 5, "main")
	service, _ := serveSearch(t, plain)
	routed := withoutIndexes(plain, service)
	for _, request := range searchRequests {
		require.Equal(t,
			postSearch(t, plain, request.method, request.params),
			postSearch(t, routed, request.method, request.params), request.params)
	}

	// A cursor of the service continues on the node and the other way around.
	params := `{"filter":{"type":"message"},"limit":"3"%s}`
	var first struct {
		Result struct {
			NextCursor string `json:"next_cursor"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal([]byte(postSearch(t, routed, "event_search", fmt.Sprintf(params, ""))), &first))
	require.NotEmpty(t, first.Result.NextCursor)
	next := fmt.Sprintf(params, fmt.Sprintf(`,"cursor":%q`, first.Result.NextCursor))
	require.Equal(t, postSearch(t, plain, "event_search", next), postSearch(t, routed, "event_search", next))
}

func TestSearchFallsBackToNode(t *testing.T) {
	plain := searchChain(t, 5, "main")
	behind, _ := serveSearch(t, searchChain(t, 4, "main"))
	down, server := serveSearch(t, plain)
	server.Close()
	for _, test := range []struct {
		name    string
		service *SearchService
		cause   string
	}{
		{"behind", behind, "the search service has not indexed all heights from 1 to 5"},
		{"down", down, "connection refused"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := test.service
			routed := withService(plain, service)
			for _, request := range searchRequests {
				require.Equal(t,
					postSearch(t, plain, request.method, request.params),
					postSearch(t, routed, request.method, request.params), request.params)
			}
			// Without its own indexes the node reports what is wrong with the service.
			for _, method := range []string{"tx_search", "block_search"} {
				reply := postSearch(t, withoutIndexes(plain, service), method, `{"query":"tx.height > 0"}`)
				require.Contains(t, reply, test.cause)
			}
		})
	}

	t.Run("behind, but past the upper bound", func(t *testing.T) {
		for _, request := range []struct{ method, params string }{
			{"tx_search", `{"query":"message.action EXISTS AND tx.height < 5"}`},
			{"tx_search", `{"filter":{"min_height":"1","max_height":"4"}}`},
			{"block_search", `{"query":"block.height <= 4 AND epoch.number > 1"}`},
			{"event_search", `{"filter":{"type":"epoch","max_height":"4"}}`},
		} {
			require.Equal(t,
				postSearch(t, plain, request.method, request.params),
				postSearch(t, withoutIndexes(plain, behind), request.method, request.params), request.params)
		}
	})

	t.Run("another chain", func(t *testing.T) {
		service, _ := serveSearch(t, searchChain(t, 5, "other"))
		routed := withService(plain, service)
		params := `{"query":"tx.height > 0","prove":true}`
		require.Equal(t, postSearch(t, plain, "tx_search", params), postSearch(t, routed, "tx_search", params))
		require.Contains(t, postSearch(t, withoutIndexes(plain, service), "tx_search", params), "is not at index 0 of block 1")
		reply := postSearch(t, withoutIndexes(plain, service), "block_search", `{"query":"block.height = 3"}`)
		require.Contains(t, reply, "another block at height 3")
	})
}

func TestSearchFallbackLimit(t *testing.T) {
	env := searchChain(t, 2, "main")
	service, server := serveSearch(t, env)
	server.Close()
	env.SearchService = service
	for range maxSearchFallbacks {
		service.fallbacks <- struct{}{}
	}
	_, err := env.TxSearch(&rpctypes.Context{}, "tx.height > 0", false, nil, nil, "")
	require.EqualError(t, err, "too many searches are running, try again")

	<-service.fallbacks
	for range 2 {
		result, err := env.TxSearch(&rpctypes.Context{}, "tx.height > 0", false, nil, nil, "")
		require.NoError(t, err)
		require.Equal(t, 4, result.TotalCount)
	}
}

func TestSearchWaitsForNewBlock(t *testing.T) {
	plain := searchChain(t, 5, "main")
	served := searchChain(t, 5, "main")
	service, _ := serveSearch(t, served)
	events := eventsearch.New(dbm.NewMemDB())
	for h := int64(1); h <= 4; h++ {
		response, err := plain.StateStore.LoadFinalizeBlockResponse(h)
		require.NoError(t, err)
		require.NoError(t, events.IndexBlock(h, plain.BlockStore.LoadBlock(h), response))
	}
	served.EventIndex = events
	routed := withoutIndexes(plain, service)

	// The service indexes the newest block while the search waits for it.
	go func() {
		time.Sleep(searchCatchUp / 5)
		response, err := plain.StateStore.LoadFinalizeBlockResponse(5)
		if err == nil {
			err = events.IndexBlock(5, plain.BlockStore.LoadBlock(5), response)
		}
		if err != nil {
			t.Error(err)
		}
	}()
	params := `{"filter":{"type":"message"}}`
	require.Equal(t, postSearch(t, plain, "event_search", params), postSearch(t, routed, "event_search", params))
}

// A service that stays behind delays only the searches right after a block.
func TestSearchStopsWaitingForService(t *testing.T) {
	plain := searchChain(t, 5, "main")
	behind, _ := serveSearch(t, searchChain(t, 4, "main"))
	routed := withService(plain, behind)
	params := `{"query":"tx.height > 0"}`
	postSearch(t, routed, "tx_search", params)
	start := time.Now()
	require.Equal(t, postSearch(t, plain, "tx_search", params), postSearch(t, routed, "tx_search", params))
	require.Less(t, time.Since(start), searchCatchUp/2)
}
