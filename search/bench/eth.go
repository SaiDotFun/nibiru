package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"strings"
)

var ethMethods = append([]string{"eth_getLogs", "eth_getBlockReceipts"}, ethTxMethods...)

// ethTxMethods take the hash of a transaction.
var ethTxMethods = []string{"eth_getTransactionReceipt", "eth_getTransactionByHash", "eth_getTransactionLogs"}

// maxLogRange stays below the node's limit for one eth_getLogs call.
const maxLogRange = 5000

func hexHeight(height int64) string { return fmt.Sprintf("0x%x", height) }

// eth sends an Ethereum JSON-RPC request, which has positional parameters.
func (c *Client) eth(method string, params ...any) (Response, error) {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return Response{}, err
	}
	request, err := http.NewRequest(http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	return c.send(request)
}

// ethResult is the result of a call that must succeed.
func (c *Client) ethResult(method string, params ...any) (any, error) {
	reply, err := c.eth(method, params...)
	if err != nil {
		return nil, err
	}
	body, _ := reply.Body.(map[string]any)
	if reply.isError() {
		return nil, fmt.Errorf("%s %v: %v", method, params, reply.Body)
	}
	return body["result"], nil
}

// ethChain is what the node's Ethereum API reports about its blocks.
type ethChain struct {
	blocks []ethBlock // starts at height 1
	hashes []string   // of all transactions
	logs   []ethLog
	failed int
	// created counts contract creations.
	created int
}

type ethBlock struct {
	hash     string
	receipts []any // replies of eth_getTransactionReceipt, in block order
}

type ethLog struct {
	height  int64
	address string
	topics  []string
}

// loadEth reads the receipts of heights 1 to last one by one, since the node has
// no eth_getBlockReceipts.
func loadEth(ctx context.Context, node *Client, last int64) (*ethChain, error) {
	c := &ethChain{blocks: make([]ethBlock, last)}
	err := eachHeight(ctx, last, func(_ context.Context, height int64) error {
		result, err := node.ethResult("eth_getBlockByNumber", hexHeight(height), false)
		if err != nil {
			return err
		}
		fields, _ := result.(map[string]any)
		block := ethBlock{hash: fmt.Sprint(fields["hash"])}
		hashes, ok := fields["transactions"].([]any)
		if !ok {
			return fmt.Errorf("no Ethereum block: %v", result)
		}
		for _, hash := range hashes {
			receipt, err := node.ethResult("eth_getTransactionReceipt", hash)
			if err != nil {
				return err
			}
			if receipt == nil {
				return fmt.Errorf("transaction %v is in the block but has no receipt", hash)
			}
			block.receipts = append(block.receipts, receipt)
		}
		c.blocks[height-1] = block
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i, block := range c.blocks {
		for _, receipt := range block.receipts {
			c.addReceipt(int64(i+1), receipt)
		}
	}
	return c, nil
}

func (c *ethChain) addReceipt(height int64, receipt any) {
	fields, _ := receipt.(map[string]any)
	c.hashes = append(c.hashes, fmt.Sprint(fields["transactionHash"]))
	if fields["status"] == "0x0" {
		c.failed++
	}
	if fields["to"] == nil {
		c.created++
	}
	logs, _ := fields["logs"].([]any)
	for _, entry := range logs {
		values, _ := entry.(map[string]any)
		log := ethLog{height: height, address: fmt.Sprint(values["address"])}
		topics, _ := values["topics"].([]any)
		for _, topic := range topics {
			log.topics = append(log.topics, fmt.Sprint(topic))
		}
		c.logs = append(c.logs, log)
	}
}

func (c *ethChain) summary() string {
	return fmt.Sprintf("%d Ethereum transactions, %d failed, %d contract creations, %d logs", len(c.hashes), c.failed, c.created, len(c.logs))
}

// logFilter draws a filter that matches at least one log in most calls.
func (c *ethChain) logFilter(r *rand.Rand) map[string]any {
	last := int64(len(c.blocks))
	log := ethLog{height: 1 + r.Int64N(last)}
	if len(c.logs) > 0 && r.IntN(12) > 0 {
		log = pick(r, c.logs)
	}
	filter := make(map[string]any)
	if r.IntN(4) == 0 {
		filter["blockHash"] = c.blocks[log.height-1].hash
	} else {
		span := pick(r, []int64{0, 5, 100, maxLogRange / 2})
		filter["fromBlock"] = hexHeight(max(1, log.height-r.Int64N(span+1)))
		filter["toBlock"] = hexHeight(min(last, log.height+r.Int64N(span+1)))
	}

	other := func() ethLog {
		if len(c.logs) == 0 || r.IntN(5) == 0 {
			return ethLog{address: "0x" + strings.Repeat("ab", 20), topics: []string{"0x" + strings.Repeat("cd", 32)}}
		}
		return pick(r, c.logs)
	}
	switch address := log.address; {
	case address == "" || r.IntN(3) == 0:
	case r.IntN(2) == 0:
		filter["address"] = address
	default:
		filter["address"] = []string{other().address, address}
	}
	if r.IntN(3) > 0 {
		topics := []any{}
		for _, topic := range log.topics[:r.IntN(len(log.topics)+1)] {
			switch r.IntN(4) {
			case 0:
				topics = append(topics, nil)
			case 1:
				alternatives := append([]string{topic}, other().topics...)
				r.Shuffle(len(alternatives), func(i, j int) { alternatives[i], alternatives[j] = alternatives[j], alternatives[i] })
				topics = append(topics, alternatives)
			default:
				topics = append(topics, topic)
			}
		}
		// A longer list excludes logs with fewer topics, even if it ends in null.
		if len(topics) < 4 && r.IntN(6) == 0 {
			topics = append(topics, nil)
		}
		filter["topics"] = topics
	}
	return filter
}

// invalidFilters are requests that the node refuses.
func (c *ethChain) invalidFilters() []any {
	hash := c.blocks[0].hash
	return []any{
		map[string]any{"fromBlock": "0x2", "toBlock": "0x1"},
		map[string]any{"blockHash": hash, "fromBlock": "0x1"},
		map[string]any{"blockHash": "0x" + strings.Repeat("12", 32)},
		map[string]any{"fromBlock": "0x1", "toBlock": "0x1", "address": "0x12"},
		map[string]any{"fromBlock": "0x1", "toBlock": "0x1", "address": 5},
		map[string]any{"fromBlock": "0x1", "toBlock": "0x1", "topics": []any{nil, nil, nil, nil, nil}},
		map[string]any{"fromBlock": "0x1", "toBlock": "0x1", "topics": []any{"0x12"}},
		map[string]any{"fromBlock": "1", "toBlock": "0x1"},
		map[string]any{"fromBlock": "0x01", "toBlock": "0x1"},
		"text",
	}
}

func ethRequest(class, method string, params ...any) Request {
	return Request{Class: class, Method: method, Params: map[string]any{"params": params}}
}

// onlyReworded reports whether both replies are errors that are equal except
// for the message.
func onlyReworded(a, b Response) bool {
	// Without the message, and nil if the reply has no error or also a result.
	rest := func(r Response) map[string]any {
		body, _ := r.Body.(map[string]any)
		details, ok := body["error"].(map[string]any)
		if _, both := body["result"]; !ok || both || details["code"] == nil {
			return nil
		}
		body, details = maps.Clone(body), maps.Clone(details)
		delete(details, "message")
		body["error"] = details
		return body
	}
	left, right := rest(a), rest(b)
	if a.Status != b.Status || left == nil || right == nil {
		return false
	}
	_, _, _, differs := firstDifference("", left, right)
	return !differs
}

// compareReply compares the service's whole reply with want.
func compareReply(want Response, service *Client, request Request, report *Report) error {
	got, err := service.eth(request.Method, request.Params["params"].([]any)...)
	if err != nil {
		return fmt.Errorf("service: %+v: %w", request, err)
	}
	tally := Tally{Calls: 1}
	body, _ := want.Body.(map[string]any)
	list, isList := body["result"].([]any)
	if want.isError() {
		tally.Errors++
	} else if body["result"] != nil && (!isList || len(list) > 0) {
		tally.Matched++
	}
	mismatch := &Mismatch{Request: request, Via: "POST", Page: 1}
	if want.Status != got.Status {
		mismatch.Path, mismatch.A, mismatch.B = "HTTP status", want.Status, got.Status
	} else if path, a, b, differs := firstDifference("", want.Body, got.Body); differs {
		mismatch.Path, mismatch.A, mismatch.B = path, a, b
	} else {
		mismatch = nil
	}
	if mismatch != nil && onlyReworded(want, got) {
		report.Reworded = append(report.Reworded, mismatch)
		mismatch = nil
	}
	if mismatch != nil {
		tally.Different++
	}
	report.add(request.Class, mismatch, tally, false)
	return nil
}

// compare checks every transaction and its receipt, every block of receipts, and
// random log filters. The receipts of a block are compared with the single receipts of the
// node, because the node has no method for a whole block.
func (c *ethChain) compare(node, service *Client, calls int, report *Report) error {
	reply := func(result any) Response {
		return Response{Status: http.StatusOK, Body: map[string]any{"jsonrpc": "2.0", "id": json.Number("1"), "result": result}}
	}
	for i, block := range c.blocks {
		for _, receipt := range block.receipts {
			hash := receipt.(map[string]any)["transactionHash"]
			request := ethRequest("eth_getTransactionReceipt", "eth_getTransactionReceipt", hash)
			if err := compareReply(reply(receipt), service, request, report); err != nil {
				return err
			}
		}
		class, all := "eth_getBlockReceipts", block.receipts
		if len(all) == 0 {
			if i%10 != 0 {
				continue
			}
			class, all = "eth_getBlockReceipts empty", []any{}
		}
		for _, id := range []any{hexHeight(int64(i + 1)), block.hash} {
			if err := compareReply(reply(all), service, ethRequest(class, "eth_getBlockReceipts", id), report); err != nil {
				return err
			}
		}
	}

	var requests []Request
	for _, method := range ethTxMethods {
		for _, hash := range []any{"0x" + strings.Repeat("12", 32), "0x12", nil} {
			requests = append(requests, ethRequest(method+" invalid", method, hash))
		}
		if method == "eth_getTransactionReceipt" {
			continue // compared above
		}
		// The node refuses to give the logs of a failed transaction.
		for _, hash := range c.hashes {
			requests = append(requests, ethRequest(method, method, hash))
		}
	}
	for _, filter := range c.invalidFilters() {
		requests = append(requests, ethRequest("eth_getLogs invalid", "eth_getLogs", filter))
	}
	r := rand.New(rand.NewPCG(1, 3))
	for range calls {
		requests = append(requests, ethRequest("eth_getLogs", "eth_getLogs", c.logFilter(r)))
	}
	for _, request := range requests {
		want, err := node.eth(request.Method, request.Params["params"].([]any)...)
		if err != nil {
			return fmt.Errorf("node: %+v: %w", request, err)
		}
		if err := compareReply(want, service, request, report); err != nil {
			return err
		}
	}
	return nil
}
