package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// restServer serves the REST routes from the RPC of a reference node. It has the
// shape of a node's replies and not every field.
func restServer(t *testing.T, rpc *Client, index string, last string, change func(url.Values, []any) []any) *Client {
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, status int, body any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	mux.HandleFunc("/cosmos/base/tendermint/v1beta1/node_info", func(w http.ResponseWriter, _ *http.Request) {
		write(w, 200, map[string]any{"default_node_info": map[string]any{"other": map[string]any{"tx_index": index}}})
	})
	mux.HandleFunc("/cosmos/base/tendermint/v1beta1/blocks/latest", func(w http.ResponseWriter, _ *http.Request) {
		write(w, 200, map[string]any{"block": map[string]any{"header": map[string]any{"height": last}}})
	})
	mux.HandleFunc(restTxs, func(w http.ResponseWriter, r *http.Request) {
		values := r.URL.Query()
		params := map[string]any{"query": strings.Join(values["events"], " AND ")}
		for from, to := range map[string]string{"page": "page", "limit": "per_page"} {
			if value := values.Get(from); value != "" && value != "0" {
				params[to] = value
			}
		}
		switch values.Get("order_by") {
		case "2":
			params["order_by"] = "desc"
		case "ORDER_BY_DESC": // a node expects the number
			write(w, 400, map[string]any{"code": 3, "message": "invalid syntax"})
			return
		}
		reply, err := rpc.Post("tx_search", params)
		if err != nil || reply.isError() {
			write(w, 400, map[string]any{"code": 3, "message": reply.field("error", "data")})
			return
		}
		txs, _ := reply.result("txs").([]any)
		if change != nil {
			txs = change(values, txs)
		}
		write(w, 200, map[string]any{"tx_responses": txs, "total": reply.result("total_count")})
	})
	mux.HandleFunc(restTxs+"/", func(w http.ResponseWriter, r *http.Request) {
		hash, err := hex.DecodeString(strings.TrimPrefix(r.URL.Path, restTxs+"/"))
		if err != nil {
			write(w, 500, map[string]any{"code": 2, "message": err.Error()})
			return
		}
		reply, err := rpc.Post("tx", map[string]any{"hash": hash})
		if err != nil || reply.isError() {
			write(w, 404, map[string]any{"code": 5, "message": "tx not found"})
			return
		}
		txs := []any{reply.field("result")}
		if change != nil {
			txs = change(nil, txs)
		}
		if len(txs) == 0 {
			write(w, 404, map[string]any{"code": 5, "message": "tx not found"})
			return
		}
		write(w, 200, map[string]any{"tx_response": txs[0]})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return NewClient(server.URL)
}

func TestRestComparison(t *testing.T) {
	rpc := testServer(t, testNode(t, "", 50), nil)
	chain, err := loadChain(context.Background(), rpc.URL, 50)
	require.NoError(t, err)
	node := restServer(t, rpc, "on", "50", nil)

	var equal Report
	require.NoError(t, compareRest(node, restServer(t, rpc, "off", "50", nil), chain, 100, 2, &equal))
	require.NoError(t, equal.print(5))
	require.NoError(t, equal.requireMatches([]string{"rest_txs", "rest_tx"}, 20))
	require.Greater(t, equal.byMethod()["rest_txs"].Errors, 10)

	for name, change := range map[string]func(url.Values, []any) []any{
		"a missing transaction": func(_ url.Values, txs []any) []any { return txs[:max(0, len(txs)-1)] },
		"the order is ignored": func(values url.Values, txs []any) []any {
			if values.Get("order_by") == "2" && len(txs) > 1 {
				txs[0], txs[len(txs)-1] = txs[len(txs)-1], txs[0]
			}
			return txs
		},
	} {
		var changed Report
		require.NoError(t, compareRest(node, restServer(t, rpc, "off", "50", change), chain, 100, 2, &changed), name)
		require.NotEmpty(t, changed.Mismatches, name)
		if name == "a missing transaction" {
			require.Positive(t, changed.byMethod()["rest_tx"].Different, name)
		}
	}
}

func TestKnownRestDifferences(t *testing.T) {
	const above, within = "500 tx (AB) is unknown, and heights 101 to 102 are not indexed yet", "500 tx (AB) is unknown, and heights 100 to 102 are not indexed yet"
	lookup, search := restRequest("rest_tx", restTxs+"/AB", nil), func(events ...string) Request {
		return restRequest("rest_txs", restTxs, url.Values{"events": events})
	}
	for _, test := range []struct {
		name    string
		request Request
		node    int
		reply   string
		known   bool
	}{
		{"neither has it", lookup, 404, above, true},
		{"the node has it", lookup, 200, above, false},
		{"a height the comparison waited for", lookup, 404, within, false},
		{"the service's words", lookup, 404, "500 heights 101..=101 are not indexed, the last indexed height is 100", true},
		{"the service's words, the node has it", lookup, 200, "500 heights 101..=101 are not indexed, the last indexed height is 100", false},
		{"the service's words, a height the comparison waited for", lookup, 404, "500 heights 100..=100 are not indexed, the last indexed height is 99", false},
		{"another error", lookup, 404, "500 other", false},
		{"range on a slash name", search("tx.height < 5", "a/b.c > 1.5"), 200, "", true},
		{"slash in a value", search("a.b = 'x/y > 5'"), 200, "", false},
	} {
		mismatch := &Mismatch{Request: test.request, A: test.node, B: test.reply}
		require.Equal(t, test.known, knownRestDifference(mismatch, 100), test.name)
	}
}

func TestRestComparisonNeedsAForwardingNodeWithoutIndex(t *testing.T) {
	rpc := testServer(t, testNode(t, "", 5), nil)
	on, off := restServer(t, rpc, "on", "5", nil), restServer(t, rpc, "off", "5", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // do not wait for a node that is behind
	require.NoError(t, requireRest(ctx, on, off, 5))
	require.ErrorContains(t, requireRest(ctx, on, on, 5), "-rest-forwarding node must be off, it is on")
	require.ErrorContains(t, requireRest(ctx, off, off, 5), "-rest-node node must be on, it is off")
	require.ErrorContains(t, requireRest(ctx, on, off, 6), `at height "5" and not at 6`)
}
