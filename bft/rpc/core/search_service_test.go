package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	rpc "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/state/indexer"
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
		block.ChainID = "search-test"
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
		ChainID: "search-test", InitialHeight: 1, LastBlockHeight: height,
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
	for _, name := range []string{"tx", "tx_search", "block_search", "event_search"} {
		routes[name] = env.GetRoutes()[name]
	}
	type coverage struct {
		ChainID     string                    `json:"chain_id"`
		HighestHash string                    `json:"highest_hash"`
		Coverage    []eventsearch.HeightRange `json:"coverage"`
	}
	routes["coverage"] = rpc.NewRPCFunc(func(*rpctypes.Context) (*coverage, error) {
		ranges, err := env.EventIndex.Coverage()
		if err != nil || len(ranges) == 0 {
			return &coverage{}, err
		}
		top := env.BlockStore.LoadBlockMeta(ranges[len(ranges)-1].MaxHeight)
		return &coverage{top.Header.ChainID, top.BlockID.Hash.String(), ranges}, nil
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

// serveSplit starts a service that reports the coverage of one index and
// answers searches from another, as if it changed between the two calls.
func serveSplit(t *testing.T, coverage, searches *Environment) *SearchService {
	t.Helper()
	first, second := searchHandler(coverage), searchHandler(searches)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(`"method":"coverage"`)) {
			first.ServeHTTP(w, r)
		} else {
			second.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	service, err := NewSearchService(server.URL)
	require.NoError(t, err)
	return service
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
	{"tx_search", `{"query":"tx.height > 5"}`},
	{"tx_search", `{"query":"tx.height >= 4 AND tx.height <= 900"}`},
	{"tx_search", `{"filter":{"min_height":"2"}}`},
	{"tx_search", `{"filter":{"min_height":"2","max_height":"900"}}`},
	{"tx_search", `{"query":"tx.height >"}`},
	{"tx_search", `{}`},
	{"block_search", `{"query":"epoch.number >= 2","page":"1","per_page":"2","order_by":"asc"}`},
	{"block_search", `{"query":"epoch.number = 99"}`},
	{"block_search", `{"query":"epoch.number >"}`},
	{"block_search", `{"query":""}`},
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

	// Too long once the node adds its height, so its own index answers.
	long := fmt.Sprintf(`{"query":"message.action = '<send>' AND note.text = '%s'"}`, strings.Repeat("x", maxQueryLength-50))
	want := postSearch(t, plain, "tx_search", long)
	require.Contains(t, want, `"total_count":"0"`)
	require.Equal(t, want, postSearch(t, withService(plain, service), "tx_search", long))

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
			for method, params := range map[string]string{
				"tx_search": `{"query":"tx.height <= 5"}`, "block_search": `{"query":"block.height <= 5"}`,
			} {
				reply := postSearch(t, withoutIndexes(plain, service), method, params)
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

	// The node's blocks no longer match, although the chain ID is the same.
	t.Run("reset chain", func(t *testing.T) {
		requireNodeAnswers(t, plain, searchChain(t, 5, "other"), "does not have the search service's block at height 5")
	})
	t.Run("another chain ID", func(t *testing.T) {
		other := searchChain(t, 5, "main")
		service, _ := serveSearch(t, other)
		renamed := withoutIndexes(plain, service)
		state, err := plain.StateStore.Load()
		require.NoError(t, err)
		state.ChainID = "renamed"
		renamed.StateStore = sm.NewStore(dbm.NewMemDB(), sm.StoreOptions{})
		require.NoError(t, renamed.StateStore.Save(state))
		require.Contains(t, postSearch(t, renamed, "tx_search", `{"query":"tx.height = 3"}`), `follows chain \"search-test\", not \"renamed\"`)
	})
	t.Run("ahead of the node", func(t *testing.T) {
		requireNodeAnswers(t, plain, searchChain(t, 8, "main"), "does not have the search service's block at height 8")
	})
}

// requireNodeAnswers checks that a node does not use the indexes of served, not
// even for a search of heights that both have.
func requireNodeAnswers(t *testing.T, plain, served *Environment, cause string) {
	t.Helper()
	service, _ := serveSearch(t, served)
	for _, request := range append(searchRequests, []struct{ method, params string }{
		{"tx_search", `{"query":"tx.height = 3"}`},
		{"block_search", `{"query":"block.height = 3"}`},
		{"event_search", `{"filter":{"type":"message","min_height":"3","max_height":"3"}}`},
	}...) {
		require.Equal(t,
			postSearch(t, plain, request.method, request.params),
			postSearch(t, withService(plain, service), request.method, request.params), request.params)
	}
	require.Contains(t, postSearch(t, withoutIndexes(plain, service), "tx_search", `{"query":"tx.height = 3"}`), cause)
}

// The service can index more blocks, or change, after it reported its coverage.
func TestSearchServiceChangesAfterCoverage(t *testing.T) {
	plain := searchChain(t, 5, "main")
	grown := serveSplit(t, plain, searchChain(t, 8, "main"))
	for _, request := range searchRequests {
		if request.method != "event_search" {
			require.Equal(t,
				postSearch(t, plain, request.method, request.params),
				postSearch(t, withoutIndexes(plain, grown), request.method, request.params), request.params)
		}
		require.Equal(t,
			postSearch(t, plain, request.method, request.params),
			postSearch(t, withService(plain, grown), request.method, request.params), request.params)
	}

	other := withService(plain, serveSplit(t, plain, searchChain(t, 5, "other")))
	for method, params := range map[string]string{
		"tx_search":    `{"query":"tx.height > 0","prove":true}`,
		"block_search": `{"query":"block.height = 3"}`,
	} {
		require.Equal(t, postSearch(t, plain, method, params), postSearch(t, other, method, params), params)
	}
}

// indexOnly replaces the transaction and event indexes with ones that hold only
// these heights.
func indexOnly(t *testing.T, env *Environment, heights ...int64) {
	t.Helper()
	txs, events := kv.NewTxIndex(dbm.NewMemDB()), eventsearch.New(dbm.NewMemDB())
	for _, h := range heights {
		block := env.BlockStore.LoadBlock(h)
		response, err := env.StateStore.LoadFinalizeBlockResponse(h)
		require.NoError(t, err)
		require.NoError(t, events.IndexBlock(h, block, response))
		batch := txindex.NewBatch(2)
		for i, tx := range block.Txs {
			require.NoError(t, batch.Add(&abci.TxResult{Height: h, Index: uint32(i), Tx: tx, Result: *response.TxResults[i]}))
		}
		require.NoError(t, txs.AddBatch(batch))
	}
	env.TxIndexer, env.EventIndex = txs, events
}

// A hole above the search can hold a later inclusion of a transaction, so the
// service may not answer from the range below it.
func TestSearchServiceWithHole(t *testing.T) {
	plain, served := searchChain(t, 6, "main"), searchChain(t, 6, "main")
	indexOnly(t, served, 1, 2, 3, 4, 6)
	service, _ := serveSearch(t, served)
	params := `{"query":"tx.height = 2"}`
	require.Equal(t, postSearch(t, plain, "tx_search", params), postSearch(t, withService(plain, service), "tx_search", params))
	require.Contains(t, postSearch(t, withoutIndexes(plain, service), "tx_search", params), "has not indexed all heights from 2 to 2")
}

// A node can keep index entries below its lowest block.
func TestSearchBelowLowestBlock(t *testing.T) {
	plain, served := searchChain(t, 5, "main"), searchChain(t, 5, "main")
	indexOnly(t, served, 4, 5)
	service, _ := serveSearch(t, served)
	state, err := plain.StateStore.Load()
	require.NoError(t, err)
	_, _, err = plain.BlockStore.(*store.BlockStore).PruneBlocks(4, state)
	require.NoError(t, err)
	require.EqualValues(t, 4, plain.BlockStore.Base())

	for query, cause := range map[string]string{
		"tx.height <= 2": "has not indexed all heights from 1 to 2",
		"tx.height > 0":  "has not indexed all heights from 1 to 5",
	} {
		params := fmt.Sprintf(`{"query":%q}`, query)
		require.Equal(t, postSearch(t, plain, "tx_search", params), postSearch(t, withService(plain, service), "tx_search", params))
		require.Contains(t, postSearch(t, withoutIndexes(plain, service), "tx_search", params), cause)
	}
	params := `{"query":"tx.height >= 4"}`
	require.Equal(t, postSearch(t, plain, "tx_search", params), postSearch(t, withoutIndexes(plain, service), "tx_search", params))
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
	plain, served := searchChain(t, 5, "main"), searchChain(t, 5, "main")
	service, _ := serveSearch(t, served)
	events := eventsearch.New(dbm.NewMemDB())
	index := func(h int64) error {
		response, err := plain.StateStore.LoadFinalizeBlockResponse(h)
		if err != nil {
			return err
		}
		return events.IndexBlock(h, plain.BlockStore.LoadBlock(h), response)
	}
	for h := int64(1); h <= 4; h++ {
		require.NoError(t, index(h))
	}
	served.EventIndex = events // reports the coverage
	routed := withService(plain, service)
	routed.TxIndexer = unusedTxIndex{plain.TxIndexer, t}

	// The service indexes the newest block while the search waits for it.
	go func() {
		time.Sleep(searchCatchUp / 5)
		if err := index(5); err != nil {
			t.Error(err)
		}
	}()
	params := `{"query":"tx.height > 0"}`
	require.Equal(t, postSearch(t, plain, "tx_search", params), postSearch(t, routed, "tx_search", params))
}

// Without its own indexes the node ends a search without an upper height where
// the service ends. A height that the search names must still be indexed.
func TestSearchWithoutIndexEndsAtService(t *testing.T) {
	plain, shorter := searchChain(t, 5, "main"), searchChain(t, 4, "main")
	service, _ := serveSearch(t, shorter)
	routed := withoutIndexes(plain, service)
	start := time.Now()
	for _, request := range []struct{ method, params string }{
		{"tx_search", `{"query":"tx.height > 0","order_by":"desc"}`},
		{"tx_search", `{"query":"message.action = '<send>'","prove":true}`},
		{"tx_search", `{"query":"tx.height > 4"}`},
		{"tx_search", `{"filter":{"events":[{"type":"message","attributes":[{"key":"action","exists":true}]}]}}`},
		{"block_search", `{"query":"epoch.number > 0"}`},
		{"event_search", `{"filter":{"type":"epoch"}}`},
	} {
		require.Equal(t,
			postSearch(t, shorter, request.method, request.params),
			postSearch(t, routed, request.method, request.params), request.params)
	}
	require.Less(t, time.Since(start), searchCatchUp, "the node waited for the newest block")

	for method, params := range map[string]string{
		"tx_search": `{"query":"tx.height = 5"}`, "block_search": `{"query":"block.height >= 2 AND block.height <= 5"}`,
		"event_search": `{"filter":{"max_height":"5"}}`,
	} {
		require.Contains(t, postSearch(t, routed, method, params), "has not indexed all heights")
	}
	far := withoutIndexes(searchChain(t, 5+maxSearchLag, "main"), service)
	require.Contains(t, postSearch(t, far, "tx_search", `{"query":"tx.height > 0"}`), "too far behind")
}

func TestTxFromSearchService(t *testing.T) {
	plain := searchChain(t, 5, "main")
	service, server := serveSearch(t, plain)
	behind, _ := serveSearch(t, searchChain(t, 4, "main"))
	params := func(tx types.Tx, prove bool) string {
		return fmt.Sprintf(`{"hash":%q,"prove":%t}`, base64.StdEncoding.EncodeToString(tx.Hash()), prove)
	}
	old, newest, unknown := types.Tx("main-3-1"), types.Tx("main-5-0"), types.Tx("unknown")

	for _, request := range []string{params(old, false), params(old, true), params(newest, true), params(unknown, false)} {
		require.Equal(t, postSearch(t, plain, "tx", request), postSearch(t, withoutIndexes(plain, service), "tx", request))
	}
	require.Contains(t, postSearch(t, plain, "tx", params(unknown, false)), "not found")

	// A service that lacks a block finds what it has, and cannot rule out the rest.
	routed := withoutIndexes(plain, behind)
	require.Equal(t, postSearch(t, plain, "tx", params(old, true)), postSearch(t, routed, "tx", params(old, true)))
	for _, tx := range []types.Tx{newest, unknown} {
		reply := postSearch(t, routed, "tx", params(tx, false))
		require.Contains(t, reply, "heights 5 to 5 are not indexed yet")
		require.NotContains(t, reply, "not found")
	}

	// The service has more blocks than the node once it answers.
	grown := withoutIndexes(plain, serveSplit(t, plain, searchChain(t, 8, "main")))
	require.Contains(t, postSearch(t, grown, "tx", params(types.Tx("main-7-0"), false)), "above the node")

	// The node's own index answers when it is on. With both off, it says so.
	server.Close()
	require.Equal(t, postSearch(t, plain, "tx", params(newest, true)), postSearch(t, withService(plain, service), "tx", params(newest, true)))
	require.Contains(t, postSearch(t, withoutIndexes(plain, service), "tx", params(old, false)), "connection refused")
	require.Contains(t, postSearch(t, withoutIndexes(plain, nil), "tx", params(old, false)), "transaction indexing is disabled")
}

// The node answers if the service does not index the newest block in time. Later
// searches at the same height do not wait again.
func TestSearchStopsWaitingForService(t *testing.T) {
	plain := searchChain(t, 5, "main")
	behind, _ := serveSearch(t, searchChain(t, 4, "main"))
	routed := withService(plain, behind)
	params := `{"query":"tx.height > 0"}`
	want := postSearch(t, plain, "tx_search", params)
	require.Equal(t, want, postSearch(t, routed, "tx_search", params))
	start := time.Now()
	require.Equal(t, want, postSearch(t, routed, "tx_search", params))
	require.Less(t, time.Since(start), searchCatchUp/2)
}

// A service that accepts requests and never replies must leave the node time to
// answer within the limits of its RPC server.
func TestSearchServiceHangs(t *testing.T) {
	plain := searchChain(t, 2, "main")
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-done }))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(done) })
	service, err := NewSearchService(server.URL)
	require.NoError(t, err)
	params := `{"query":"tx.height > 0"}`
	start := time.Now()
	require.Equal(t, postSearch(t, plain, "tx_search", params), postSearch(t, withService(plain, service), "tx_search", params))
	require.Less(t, time.Since(start), 2*searchCoverageTimeout)
}

// Bounded searches do not need the newest blocks, but a service that stopped
// following the chain must not answer them either.
func TestSearchServiceStoppedFollowing(t *testing.T) {
	service, _ := serveSearch(t, searchChain(t, 5, "main"))
	params := `{"query":"tx.height = 2"}`

	near := searchChain(t, 5+maxSearchLag, "main")
	require.Equal(t, postSearch(t, near, "tx_search", params), postSearch(t, withoutIndexes(near, service), "tx_search", params))

	far := searchChain(t, 6+maxSearchLag, "main")
	require.Equal(t, postSearch(t, far, "tx_search", params), postSearch(t, withService(far, service), "tx_search", params))
	require.Contains(t, postSearch(t, withoutIndexes(far, service), "tx_search", params), "too far behind 36")
}

type unusedTxIndex struct {
	txindex.TxIndexer
	t *testing.T
}

func (i unusedTxIndex) Search(context.Context, *query.Query) ([]*abci.TxResult, error) {
	i.t.Error("the node searched its own transactions")
	return nil, nil
}

type unusedBlockIndex struct {
	indexer.BlockIndexer
	t *testing.T
}

func (i unusedBlockIndex) Search(context.Context, *query.Query) ([]int64, error) {
	i.t.Error("the node searched its own blocks")
	return nil, nil
}

// The service already counted the matches, so its error for a page out of range
// is the answer.
func TestSearchServicePageOutOfRange(t *testing.T) {
	plain := searchChain(t, 5, "main")
	service, _ := serveSearch(t, plain)
	routed := withService(plain, service)
	routed.TxIndexer = unusedTxIndex{plain.TxIndexer, t}
	routed.BlockIndexer = unusedBlockIndex{plain.BlockIndexer, t}
	for _, request := range []struct{ method, params, err string }{
		{"tx_search", `{"query":"tx.height > 0","per_page":"4","page":"4"}`, "page should be within [1, 3] range, given 4"},
		{"tx_search", `{"query":"message.action = 'absent'","page":"0"}`, "page should be within [1, 1] range, given 0"},
		{"block_search", `{"query":"block.height > 0","per_page":"2","page":"9"}`, "page should be within [1, 3] range, given 9"},
	} {
		reply := postSearch(t, routed, request.method, request.params)
		require.Contains(t, reply, request.err)
		require.Equal(t, postSearch(t, plain, request.method, request.params), reply)
	}
}
