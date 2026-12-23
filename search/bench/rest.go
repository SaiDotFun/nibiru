package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

const restTxs = "/cosmos/tx/v1beta1/txs"

// rest calls a route of a node's REST server.
func (c *Client) rest(path string, values url.Values) (Response, error) {
	request, err := http.NewRequest(http.MethodGet, c.URL+path+"?"+values.Encode(), nil)
	if err != nil {
		return Response{}, err
	}
	return c.send(request)
}

// field returns the value under names in a reply, or nil.
func (r Response) field(names ...string) any {
	value := r.Body
	for _, name := range names {
		object, _ := value.(map[string]any)
		value = object[name]
	}
	return value
}

// requireRest checks what the comparison depends on. The first node must answer
// from its own index. The second must have none, since a node with an index
// answers by itself when the service fails, and nobody would notice.
func requireRest(ctx context.Context, node, forwarding *Client, last int64) error {
	for _, side := range []struct {
		name, index string
		client      *Client
	}{{"-rest-node", "on", node}, {"-rest-forwarding", "off", forwarding}} {
		info, err := side.client.rest("/cosmos/base/tendermint/v1beta1/node_info", nil)
		if err != nil {
			return err
		}
		if index := info.field("default_node_info", "other", "tx_index"); index != side.index {
			return fmt.Errorf("the transaction index of the %s node must be %s, it is %v", side.name, side.index, index)
		}
		for {
			block, err := side.client.rest("/cosmos/base/tendermint/v1beta1/blocks/latest", nil)
			if err != nil {
				return err
			}
			text, _ := block.field("block", "header", "height").(string)
			if height, err := strconv.ParseInt(text, 10, 64); err == nil && height >= last {
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("the %s node is at height %q and not at %d", side.name, text, last)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	return nil
}

// restSearch draws a search as txSearch does. Each condition is an event.
func (q *Queries) restSearch() Request {
	class, conditions := q.txConditions()
	values := url.Values{"events": conditions}
	if q.r.IntN(3) > 0 {
		values.Set("limit", strconv.Itoa(pick(q.r, []int{1, 2, 7, 30, 100, 101, 0})))
	}
	if q.r.IntN(2) == 0 {
		values.Set("page", strconv.Itoa(pick(q.r, []int{0, 1, 1, 2, 3, 10})))
	}
	// Unspecified, ascending and descending. The route rejects the names.
	if order := pick(q.r, []string{"", "0", "1", "2"}); order != "" {
		values.Set("order_by", order)
	}
	return restRequest(strings.Replace(class, "tx_search", "rest_txs", 1), restTxs, values)
}

// restTx looks up a transaction by its hash, or a hash that nobody has.
func (q *Queries) restTx() Request {
	hash, _, _ := q.sampleTx()
	if q.r.IntN(8) == 0 {
		hash[0]++
	}
	text := hex.EncodeToString(hash)
	if q.r.IntN(2) == 0 {
		text = strings.ToUpper(text)
	}
	return restRequest("rest_tx", restTxs+"/"+text, nil)
}

func restRequest(class, path string, values url.Values) Request {
	return Request{Class: class, Method: "GET " + path, Params: map[string]any{"values": values}}
}

func (q *Queries) restInvalid() []Request {
	_, height, _ := q.sampleTx()
	valid := fmt.Sprintf("tx.height = %d", height)
	requests := []Request{
		restRequest("rest_tx invalid", restTxs+"/zz", nil),
		restRequest("rest_tx invalid", restTxs+"/0102", nil),
	}
	for _, values := range []url.Values{
		{},
		{"events": {""}},
		{"events": {"tx.height ="}},
		{"events": {"bad key = 1"}},
		{"events": {"tx.height > 1 AND tx.height < 5"}},
		{"events": {"tx.height = '5'"}},
		{"events": {"tx.height > 10", "tx.height < 5"}},
		{"events": {"tx.hash = 'zz'"}},
		{"events": {"tx.hash = 'aa'", "tx.hash = 'bb'"}},
		{"events": {strings.Repeat("a", 600) + " EXISTS"}},
		{"events": {valid}, "page": {"99999"}},
		{"events": {valid}, "page": {"-1"}},
		{"events": {valid}, "limit": {"text"}},
		{"events": {valid}, "order_by": {"ORDER_BY_DESC"}},
		{"events": {valid}, "pagination.limit": {"1"}}, // accepted and without effect
	} {
		requests = append(requests, restRequest("rest_txs invalid", restTxs, values))
	}
	return requests
}

var unknownYet = regexp.MustCompile(`is unknown, and heights (\d+) to \d+ are not indexed yet`)

// knownRestDifference accepts what knownDifference accepts for the RPC: a range
// on a name with a slash, and a hash that the first node does not have either,
// if only blocks above last could hold it. The node says so in its own words, or
// passes on the error of the service.
func knownRestDifference(m *Mismatch, last int64) bool {
	events := strings.Join(m.Request.Params["values"].(url.Values)["events"], " AND ")
	if slashRange.MatchString(quotedText.ReplaceAllString(events, "''")) {
		return true
	}
	reply, _ := m.B.(string)
	heights := unknownYet.FindStringSubmatch(reply)
	if heights == nil {
		heights = unindexedHeights.FindStringSubmatch(reply)
	}
	if m.A != http.StatusNotFound || heights == nil {
		return false
	}
	from, err := strconv.ParseInt(heights[1], 10, 64)
	m.refused = err == nil && from > last
	return m.refused
}

// compareRestReply compares one request to both nodes.
func compareRestReply(node, forwarding *Client, request Request) (*Mismatch, Tally, error) {
	tally := Tally{Calls: 1}
	path, values := strings.TrimPrefix(request.Method, "GET "), request.Params["values"].(url.Values)
	want, err := node.rest(path, values)
	if err != nil {
		return nil, tally, fmt.Errorf("node: %w", err)
	}
	got, err := forwarding.rest(path, values)
	if err != nil {
		return nil, tally, fmt.Errorf("forwarding node: %w", err)
	}
	if want.Status != http.StatusOK {
		tally.Errors++
	} else if txs, _ := want.field("tx_responses").([]any); len(txs) > 0 || want.field("tx_response") != nil {
		tally.Matched++
	}
	where, a, b, differs := firstDifference("", want.Body, got.Body)
	if want.Status != got.Status {
		// The reply of the forwarding node says why, the node's own is a page.
		text, _ := json.Marshal(got.Body)
		where, a, b, differs = "HTTP status", want.Status, fmt.Sprintf("%d %.300s", got.Status, text), true
	}
	if !differs {
		return nil, tally, nil
	}
	tally.Different++
	return &Mismatch{Request: request, Via: "GET", Page: 1, Path: where, A: a, B: b}, tally, nil
}

// compareRest sends random searches and lookups to the REST servers of a node with its own
// index and of a node that forwards searches to the service.
func compareRest(node, forwarding *Client, chain *recorded, calls, seeds int, report *Report) error {
	var mu sync.Mutex
	var group errgroup.Group
	last := int64(len(chain.txs))
	for seed := range seeds {
		group.Go(func() error {
			queries := NewQueries(Chain{}, last, uint64(seed+1))
			queries.chain, queries.live = chain, true
			requests := queries.restInvalid()
			for i := range calls {
				requests = append(requests, queries.restSearch())
				if i%4 == 0 {
					requests = append(requests, queries.restTx())
				}
			}
			for _, request := range requests {
				mismatch, tally, err := compareRestReply(node, forwarding, request)
				if err != nil {
					return fmt.Errorf("%+v: %w", request, err)
				}
				mu.Lock()
				report.add(request.Class, mismatch, tally, mismatch != nil && knownRestDifference(mismatch, last))
				mu.Unlock()
			}
			return nil
		})
	}
	return group.Wait()
}
