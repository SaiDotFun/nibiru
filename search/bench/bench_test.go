package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm"
)

var testChain = Chain{ID: "search-bench-test", Seed: 7, MeanTxs: 4, Contract: 5, Accounts: 30}

func testNode(t *testing.T, dir string, blocks int64) *Node {
	node, err := openFilled(testChain, "goleveldb", dir, blocks)
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })
	return node
}

func testServer(t *testing.T, node *Node, change func([]byte) []byte) *Client {
	handler, err := node.Handler()
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if change == nil {
			handler.ServeHTTP(w, r)
			return
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(change(recorder.Body.Bytes()))
	}))
	t.Cleanup(server.Close)
	return NewClient(server.URL)
}

func TestGeneratedBlocksLinkAndSurviveReopening(t *testing.T) {
	dir := t.TempDir()
	node, err := openFilled(testChain, "goleveldb", dir, 40)
	require.NoError(t, err)
	require.NoError(t, node.Close())

	node = testNode(t, dir, 60)
	fresh := testNode(t, "", 60)
	require.EqualValues(t, 60, node.Indexed())
	for height := int64(1); height <= 61; height++ {
		block := node.blocks.LoadBlock(height)
		require.NoError(t, block.ValidateBasic())
		require.Equal(t, fresh.blocks.LoadBlock(height).Hash(), block.Hash(), "height %d", height)
		if height > 1 {
			require.Equal(t, node.blocks.LoadBlock(height-1).Hash(), block.LastBlockID.Hash)
		}
	}
	coverage, err := node.events.Coverage()
	require.NoError(t, err)
	require.Len(t, coverage, 1)
	require.EqualValues(t, 60, coverage[0].MaxHeight)
}

func TestChainRepeatsTransactionsWithEveryOutcome(t *testing.T) {
	outcomes := make(map[[3]bool]int)
	for height := int64(1); height <= 4*repeatCycle+5; height++ {
		txs, response := testChain.Body(height)
		if origin, ok := repeatOf(height); ok {
			first, firstResponse := testChain.Body(origin)
			require.Equal(t, first[0], txs[0])
			outcomes[[3]bool{false, firstResponse.TxResults[0].IsErr(), response.TxResults[0].IsErr()}]++
		}
		if repeatsWithinBlock(height) {
			last := len(txs) - 1
			require.Equal(t, txs[0], txs[last])
			outcomes[[3]bool{true, response.TxResults[0].IsErr(), response.TxResults[last].IsErr()}]++
		}
	}
	require.Len(t, outcomes, 8)
}

func TestDumpHasTheFieldsOfBlockRecord(t *testing.T) {
	node := testNode(t, "", 30)
	var out strings.Builder
	require.NoError(t, node.Dump(&out))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 30)
	var previous []int
	for _, line := range lines {
		var record struct {
			Hash   []int `json:"hash"`
			Parent []int `json:"parent_hash"`
			Txs    []struct {
				Hash []int `json:"hash"`
			} `json:"txs"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		require.Len(t, record.Hash, 32)
		require.Len(t, record.Parent, 32)
		if previous != nil {
			require.Equal(t, previous, record.Parent)
		}
		previous = record.Hash
	}
}

func compareMany(t *testing.T, a, b *Client, count int) (map[string]*Tally, []*Mismatch) {
	report, err := compareRequests(a, b, NewQueries(testChain, 120, 3), count)
	require.NoError(t, err)
	return report.Tallies, report.Mismatches
}

func TestCompareAcceptsEqualServersAndExercisesEveryClass(t *testing.T) {
	t.Parallel()
	a := testServer(t, testNode(t, "", 120), nil)
	b := testServer(t, testNode(t, "", 120), nil)
	tallies, mismatches := compareMany(t, a, b, 1500)
	require.Empty(t, mismatches)
	for class, tally := range tallies {
		t.Logf("%-22s %+v", class, *tally)
		if strings.HasSuffix(class, "polling") {
			require.Zero(t, tally.Matched+tally.Errors, class)
			continue
		}
		if strings.HasSuffix(class, "invalid") {
			require.NotZero(t, tally.Errors, class)
			continue
		}
		require.Greater(t, tally.Matched, tally.Calls/4, class)
	}
}

func TestCompareFindsAlteredReplies(t *testing.T) {
	t.Parallel()
	node := testNode(t, "", 120)
	reference := testServer(t, node, nil)
	for name, change := range map[string][2]string{
		"total":     {`"total_count":"`, `"total_count":"1`},
		"gas":       {`"gas_used":"`, `"gas_used":"9`},
		"cursor":    {`"next_cursor":"`, `"next_cursor":"A`},
		"attribute": {`"index":true`, `"index":false`},
		"error":     {`"message":"Internal error"`, `"message":"internal error"`},
	} {
		altered := testServer(t, node, func(body []byte) []byte {
			return []byte(strings.Replace(string(body), change[0], change[1], 1))
		})
		_, mismatches := compareMany(t, reference, altered, 300)
		require.NotEmpty(t, mismatches, name)
	}
}

func TestReadCountsGrowWithMatches(t *testing.T) {
	node := testNode(t, "", 120)
	client := testServer(t, node, nil)
	search := func(query string) (matches string, scanned int64) {
		before := node.Reads.Snapshot().Scanned
		reply, err := client.Post("tx_search", map[string]any{"query": query})
		require.NoError(t, err)
		require.False(t, reply.isError(), "%v", reply.Body)
		return reply.result("total_count").(string), node.Reads.Snapshot().Scanned - before
	}
	few, fewScanned := search("bench.every = '100'")
	many, manyScanned := search("bench.every = '1'")
	require.NotEqual(t, few, many)
	require.Greater(t, manyScanned, 10*fewScanned)
}

func TestReplyThatIsNotJSONIsCompared(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "plain text")
	}))
	defer server.Close()
	reply, err := NewClient(server.URL).Post("tx", nil)
	require.NoError(t, err)
	require.Equal(t, Response{Status: 200, Body: "plain text"}, reply)
	require.True(t, reply.isError())
}

func TestCoversNeedsEveryHeight(t *testing.T) {
	client := testServer(t, testNode(t, "", 20), nil)
	require.True(t, covers(client, 20))
	require.False(t, covers(client, 21))
	gap := testServer(t, testNode(t, "", 20), func(body []byte) []byte {
		return []byte(strings.Replace(string(body), `"coverage":[`, `"coverage":[{"min_height":"1","max_height":"3"},`, 1))
	})
	require.False(t, covers(gap, 20))
}

func TestKnownDifferences(t *testing.T) {
	known := func(method, query string, refused bool) bool {
		request := Request{Method: method, Params: map[string]any{"query": query}}
		return knownDifference(&Mismatch{Request: request, refused: refused}, 100)
	}
	for _, query := range []string{"wasm-sai/perp/trade.price <= 3.5", "tx.height > 4 AND odd.path/more = 1.5", "a/b.c = DATE 2026-01-01"} {
		require.True(t, known("tx_search", query, false), query)
		require.False(t, known("block_search", query, false), query)
	}
	for _, query := range []string{
		"wasm-sai/perp/trade.price = 3", "a/b.c EXISTS", "a/b.c = '1' AND tx.height > 4",
		"odd.path = '/a/b' AND wasm.step > 3", "odd.path CONTAINS '/x < 5'",
	} {
		require.False(t, known("tx_search", query, false), query)
	}

	for _, query := range []string{
		"tx.height = 101", "a.b EXISTS AND tx.height <= 101", "tx.height < 102", "tx.height = 5000",
		"tx.height >= 101 AND tx.height <= 101", "tx.height = 99999999999999999999",
	} {
		require.True(t, known("tx_search", query, true), query)
		require.False(t, known("tx_search", query, false), "a wrong answer is never accepted: %s", query)
	}
	for _, query := range []string{
		"tx.height > 100", "tx.height >= 5000", "tx.height = 100", "tx.height < 101", "tx.height <= 102", "tx.height < 5000",
		"tx.height > 90 AND tx.height < 5000", "tx.height > 100 AND tx.height < 5000", "tx.height > 5000 AND tx.height < 200", "block.height = 5000",
		"a.b = 'tx.height = 500'", "my.tx.height = 500",
	} {
		require.False(t, known("tx_search", query, true), query)
	}
	require.True(t, known("block_search", "block.height = 5000", true))
}

func TestKnownDifferencesInAFilter(t *testing.T) {
	for _, test := range []struct {
		lowest, highest string
		known           bool
	}{{"90", "100", false}, {"90", "101", true}, {"90", "102", false}, {"101", "101", true}, {"101", "102", false}} {
		filter := map[string]any{"min_height": test.lowest, "max_height": test.highest}
		request := Request{Method: "tx_search", Params: map[string]any{"filter": filter}}
		require.Equal(t, test.known, knownDifference(&Mismatch{Request: request, refused: true}, 100), "%v", filter)
	}
}

func TestARefusedLookupIsKnownOnlyIfTheNodeHasNoSuchTransaction(t *testing.T) {
	const notFound, above = "tx (AB12) not found", "heights 105..=105 are not indexed, the last indexed height is 104"
	for _, test := range []struct {
		name          string
		node, service any
		known         bool
	}{
		{"unknown to both", notFound, above, true},
		{"the node has it", "(absent)", above, false},
		{"the node has it, error compared as a whole", "(absent)", map[string]any{"data": above}, false},
		{"another error of the node", "disk", above, false},
		{"a gap below the index", notFound, "heights 40..=45 are not indexed, the last indexed height is 104", false},
		{"a height the comparison waited for", notFound, "heights 100..=100 are not indexed, the last indexed height is 99", false},
		{"no height named", notFound, "not indexed", false},
	} {
		mismatch := &Mismatch{Request: Request{Method: "tx"}, A: test.node, B: test.service, refused: true}
		require.Equal(t, test.known, knownDifference(mismatch, 100), test.name)
	}
	require.False(t, knownDifference(&Mismatch{Request: Request{Method: "tx"}, A: notFound, B: "other text"}, 100))
}

func TestPollingIsAnEmptyPage(t *testing.T) {
	client := testServer(t, testNode(t, "", 20), nil)
	queries := NewQueries(testChain, 20, 1)
	for range 40 {
		request := queries.polling()
		reply, err := client.Post(request.Method, request.Params)
		require.NoError(t, err)
		require.Equal(t, "0", reply.result("total_count"), "%v", request.Params)
	}
}

func TestEVMLogsParseAsTheChainWritesThem(t *testing.T) {
	logs := 0
	for height := int64(1); height <= 60; height++ {
		_, response := testChain.Body(height)
		for _, result := range response.TxResults {
			for _, e := range result.Events {
				if e.Type == evm.TypeUrlEventTxLog {
					parsed, err := evm.EventTxLogFromABCIEvent(e)
					require.NoError(t, err)
					logs += len(parsed.Logs)
				}
			}
		}
	}
	require.NotZero(t, logs)
}
