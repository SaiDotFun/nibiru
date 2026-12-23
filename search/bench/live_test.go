package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
)

// fakeEth answers the Ethereum methods from a fixed chain: block 2 has two
// transactions, one of them failed, and block 5 creates a contract.
func fakeEth(t *testing.T, change func(method, body string) string) *Client {
	word := func(n int) string { return fmt.Sprintf("0x%064x", n) }
	address := func(n int) string { return fmt.Sprintf("0x%040x", n) }
	log := func(height, tx, index int, topics ...any) map[string]any {
		return map[string]any{
			"address": address(100 + index), "topics": topics, "data": "0x", "blockNumber": hexHeight(int64(height)),
			"transactionHash": word(1000 + tx), "blockHash": word(height), "logIndex": hexHeight(int64(index)),
		}
	}
	receipt := func(tx int, status string, to any, logs ...any) map[string]any {
		return map[string]any{"transactionHash": word(1000 + tx), "status": status, "to": to, "logs": append([]any{}, logs...)}
	}
	blocks := map[int][]any{
		2: {receipt(1, "0x1", address(1), log(2, 1, 0, word(7), word(8)), log(2, 1, 1, word(7))), receipt(2, "0x0", address(1))},
		5: {receipt(3, "0x1", nil, log(5, 3, 0, word(9), word(8), word(7)))},
	}
	matches := func(filter, log map[string]any) bool {
		oneOf := func(want any, got any) bool {
			list, isList := want.([]any)
			return want == nil || want == got || isList && slices.Contains(list, got)
		}
		topics, _ := filter["topics"].([]any)
		has := log["topics"].([]any)
		if !oneOf(filter["address"], log["address"]) || len(topics) > len(has) {
			return false
		}
		for i, topic := range topics {
			if !oneOf(topic, has[i]) {
				return false
			}
		}
		return true
	}
	number := func(v any) (n int) {
		_, _ = fmt.Sscanf(fmt.Sprint(v), "0x%x", &n)
		return n
	}
	find := func(hash any) map[string]any {
		for _, block := range blocks {
			for _, r := range block {
				if r := r.(map[string]any); r["transactionHash"] == hash {
					return r
				}
			}
		}
		return nil
	}
	answer := func(method string, params []any) any {
		switch method {
		case "eth_getBlockByNumber":
			hashes := []any{}
			for _, r := range blocks[number(params[0])] {
				hashes = append(hashes, r.(map[string]any)["transactionHash"])
			}
			return map[string]any{"hash": word(number(params[0])), "transactions": hashes}
		case "eth_getTransactionReceipt":
			if r := find(params[0]); r != nil {
				return r
			}
			return nil
		case "eth_getTransactionByHash":
			if r := find(params[0]); r != nil {
				return map[string]any{"hash": params[0], "to": r["to"], "gasPrice": "0x0"}
			}
			return nil
		case "eth_getTransactionLogs":
			r := find(params[0])
			if r == nil || r["status"] == "0x0" {
				return errors.New("no logs")
			}
			return r["logs"]
		case "eth_getBlockReceipts":
			return append([]any{}, blocks[number(params[0])]...)
		}
		found := []any{}
		filter, ok := params[0].(map[string]any)
		if !ok {
			return found
		}
		from, to := number(filter["fromBlock"]), number(filter["toBlock"])
		if hash := filter["blockHash"]; hash != nil {
			from, to = number(hash), number(hash)
		}
		for height := from; height <= to && height <= 10; height++ {
			for _, r := range blocks[height] {
				for _, log := range r.(map[string]any)["logs"].([]any) {
					if matches(filter, log.(map[string]any)) {
						found = append(found, log)
					}
				}
			}
		}
		return found
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Method string
			Params []any
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": 1}
		if result := answer(call.Method, call.Params); result == nil {
			reply["result"] = nil
		} else if err, failed := result.(error); failed {
			reply["error"] = map[string]any{"code": -32000, "message": err.Error()}
		} else {
			reply["result"] = result
		}
		body, _ := json.Marshal(reply)
		text := string(body)
		if change != nil {
			text = change(call.Method, text)
		}
		fmt.Fprint(w, text)
	}))
	t.Cleanup(server.Close)
	return NewClient(server.URL)
}

func TestEthComparisonCoversEveryMethod(t *testing.T) {
	node := fakeEth(t, nil)
	chain, err := loadEth(context.Background(), node, 10)
	require.NoError(t, err)
	require.Equal(t, "3 Ethereum transactions, 1 failed, 1 contract creations, 3 logs", chain.summary())
	var report Report
	require.NoError(t, chain.compare(node, fakeEth(t, nil), 200, &report))
	require.Empty(t, report.Mismatches)
	methods := report.byMethod()
	require.Equal(t, 3, methods["eth_getTransactionReceipt"].Matched)
	require.Equal(t, 3, methods["eth_getTransactionByHash"].Matched)
	require.Equal(t, 2, methods["eth_getTransactionLogs"].Matched)
	require.Equal(t, 4, methods["eth_getTransactionLogs"].Errors, "the failed transaction and three unknown hashes")
	require.Equal(t, 4, methods["eth_getBlockReceipts"].Matched, "two blocks by number and by hash")
	require.Greater(t, methods["eth_getLogs"].Matched, 100)
	require.Greater(t, methods["eth_getLogs"].Calls, methods["eth_getLogs"].Matched, "some filters match nothing")
}

func TestEthComparisonFindsChanges(t *testing.T) {
	node := fakeEth(t, nil)
	chain, err := loadEth(context.Background(), node, 10)
	require.NoError(t, err)
	for method, change := range map[string][2]string{
		"eth_getLogs":               {`"data":"0x"`, `"data":"0x00"`},
		"eth_getTransactionReceipt": {`"status":"0x0"`, `"status":"0x1"`},
		"eth_getBlockReceipts":      {`"to":null`, `"to":"0x"`},
		"eth_getTransactionByHash":  {`"gasPrice":"0x0"`, `"gasPrice":"0x1"`},
		"eth_getTransactionLogs":    {`"error":{"code":-32000,"message":"no logs"}`, `"result":[]`},
	} {
		service := fakeEth(t, func(called, body string) string {
			if called == method {
				return strings.Replace(body, change[0], change[1], 1)
			}
			return body
		})
		var report Report
		require.NoError(t, chain.compare(node, service, 50, &report))
		require.NotEmpty(t, report.Mismatches, method)
		for _, mismatch := range report.Mismatches {
			require.Equal(t, method, mismatch.Request.Method)
		}
		require.ErrorContains(t, report.print(0), "requests differ")
	}
}

func TestOnlyTheTextOfAnEthErrorMayDiffer(t *testing.T) {
	reply := func(text string) Response {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		var body any
		require.NoError(t, decoder.Decode(&body))
		return Response{Status: http.StatusOK, Body: body}
	}
	node := reply(`{"id":1,"error":{"code":-32602,"message":"a"}}`)
	require.True(t, onlyReworded(node, reply(`{"id":1,"error":{"code":-32602,"message":"b"}}`)))
	for _, other := range []string{
		`{"id":1,"error":{"code":-32000,"message":"a"}}`,
		`{"id":1,"error":{"message":"b"}}`,
		`{"id":2,"error":{"code":-32602,"message":"b"}}`,
		`{"id":1,"error":{"code":-32602,"message":"b","data":"c"}}`,
		`{"id":1,"error":{"code":-32602,"message":"b"},"result":null}`,
		`{"id":1,"result":null}`,
		`{"id":1,"result":[]}`,
	} {
		require.False(t, onlyReworded(node, reply(other)), other)
		require.False(t, onlyReworded(reply(other), node), other)
	}
	status := node
	status.Status = http.StatusInternalServerError
	require.False(t, onlyReworded(node, status))
}

func TestBlockSearchesDrawRareEventsToo(t *testing.T) {
	event := func(kind, value string) abci.Event {
		return abci.Event{Type: kind, Attributes: []abci.EventAttribute{{Key: "k", Value: value, Index: true}}}
	}
	chain := &recorded{}
	for height := range 50 {
		events := []abci.Event{event("common", "1"), event("common", "2")}
		if height == 40 {
			events = append(events, event("rare", "3"))
		}
		chain.results = append(chain.results, &abci.ResponseFinalizeBlock{Events: events})
	}
	chain.index()
	r, rare := rand.New(rand.NewPCG(1, 1)), 0
	for range 200 {
		height, events := chain.BlockEvents(r, 50)
		require.Len(t, events, 1)
		require.Contains(t, chain.results[height-1].Events, events[0])
		if events[0].Type == "rare" {
			require.EqualValues(t, 41, height)
			rare++
		}
	}
	require.Greater(t, rare, 60)
}

func TestAnEmptyChainDoesNotPass(t *testing.T) {
	var report Report
	report.add("tx_search height", nil, Tally{Calls: 9, Matched: 2}, false)
	report.add("tx_search", nil, Tally{Calls: 1, Matched: 1}, false)
	require.NoError(t, report.requireMatches([]string{"tx_search"}, 3))
	require.ErrorContains(t, report.requireMatches([]string{"tx_search"}, 4), "fewer than 4 replies with matches: tx_search 3")
	require.ErrorContains(t, report.requireMatches([]string{"tx_search", "eth_getLogs"}, 3), "eth_getLogs 0")
}

func TestReportCountsRefusedHeights(t *testing.T) {
	var report Report
	report.add("tx_search", &Mismatch{refused: true}, Tally{Calls: 1, Different: 1}, true)
	report.add("tx_search", &Mismatch{}, Tally{Calls: 1, Different: 1}, true)
	report.add("tx_search", &Mismatch{}, Tally{Calls: 1, Different: 1}, false)
	require.Equal(t, 1, report.Refused)
	require.Len(t, report.Mismatches, 1)
	require.Equal(t, Tally{Calls: 3, Different: 1, Known: 2}, report.byMethod()["tx_search"])

	// A refused poll stays a difference, listed after the others.
	poll := &Mismatch{Request: Request{Class: "tx_search polling"}, refused: true}
	report.Mismatches = append([]*Mismatch{poll}, report.Mismatches...)
	require.Equal(t, 1, report.pollsLast())
	require.Same(t, poll, report.Mismatches[1])
}

// Blocks that arrive during the comparison must not change any answer.
func TestLiveSearchesIgnoreNewBlocks(t *testing.T) {
	// No transaction up to here is included again above it.
	const last = repeatCycle + 13
	still := testServer(t, testNode(t, "", last), nil)
	growing := testNode(t, "", last)
	client := testServer(t, growing, nil)
	chain, err := loadChain(context.Background(), client.URL, last)
	require.NoError(t, err)
	want, _ := testChain.Body(7)
	got, _ := chain.Body(7)
	require.Equal(t, want, got)

	for range 40 {
		require.NoError(t, growing.Commit())
	}
	var report Report
	require.NoError(t, compareLive(still, client, chain, 300, 2, &report))
	require.NoError(t, report.print(5))
	require.NoError(t, report.requireMatches(cosmosMethods, 20))
}
