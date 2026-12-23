package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"unicode/utf8"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// Request is one RPC call. Class groups similar calls in a report.
type Request struct {
	Class  string         `json:"class"`
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
	// Pages above one follow next_cursor on each server.
	Pages int `json:"pages,omitempty"`
}

// Queries draws random calls whose operands come from the chain's own events,
// so most of them have matches.
type Queries struct {
	chain interface {
		Body(height int64) (types.Txs, *abci.ResponseFinalizeBlock)
		// BlockEvents picks a height and events of its block for block_search.
		BlockEvents(r *rand.Rand, last int64) (int64, []abci.Event)
	}
	last int64
	r    *rand.Rand
	// live is set for a chain that keeps growing. Every search then ends at or
	// below last, so that both servers answer from the same blocks.
	live bool
}

func NewQueries(chain Chain, last int64, seed uint64) *Queries {
	return &Queries{chain: chain, last: last, r: rand.New(rand.NewPCG(seed, 1))}
}

func pick[T any](r *rand.Rand, from []T) T { return from[r.IntN(len(from))] }

func (q *Queries) Next() Request {
	if q.live && q.r.IntN(5) == 0 {
		return q.blockSearch() // a real chain has few kinds of block events
	}
	switch n := q.r.IntN(100); {
	case n < 32:
		return q.txSearch()
	case n < 35:
		return q.polling()
	case n < 45:
		return q.txFilter()
	case n < 55:
		return q.tx()
	case n < 70:
		return q.blockSearch()
	case n < 90:
		return q.eventSearch()
	default:
		return q.invalid()
	}
}

func (q *Queries) height() int64 { return 1 + q.r.Int64N(q.last) }

// sampleTx picks a transaction. The heights that repeat transactions are drawn
// more often than their share of the chain.
func (q *Queries) sampleTx() (hash []byte, height int64, result *abci.ExecTxResult) {
	for {
		height = q.height()
		if q.r.IntN(6) == 0 && q.last > repeatCycle && !q.live {
			height = repeatCycle * (1 + q.r.Int64N(q.last/repeatCycle))
			height -= pick(q.r, []int64{0, 18})
		}
		txs, response := q.chain.Body(height)
		if len(txs) > 0 {
			i := q.r.IntN(len(txs))
			if q.r.IntN(2) == 0 {
				i = 0
			}
			return txs[i].Hash(), height, response.TxResults[i]
		}
	}
}

func usable(e abci.Event) bool { return len(e.Attributes) > 0 }

func (q *Queries) sampleEvent(events []abci.Event) (abci.Event, bool) {
	for range 20 {
		if len(events) == 0 {
			break
		}
		if e := pick(q.r, events); usable(e) {
			return e, true
		}
	}
	return abci.Event{}, false
}

func isNumber(s string) bool {
	_, err := strconv.ParseFloat(s, 64)
	return err == nil && !strings.ContainsAny(s, "eExXnN_+-")
}

func (q *Queries) condition(e abci.Event) string {
	a := pick(q.r, e.Attributes)
	key, value := e.Type+"."+a.Key, a.Value
	text := strings.TrimSpace(strings.Trim(value, `"`))
	comparison := pick(q.r, []string{"<", "<=", ">", ">=", "="})
	switch n := q.r.IntN(20); {
	case n < 2:
		return key + " EXISTS"
	case n < 5 && len(value) > 0:
		start := q.r.IntN(len(value))
		end := min(len(value), start+1+q.r.IntN(8))
		if part := value[start:end]; utf8.ValidString(part) {
			return key + " CONTAINS '" + part + "'"
		}
	case n < 14 && isNumber(text):
		return key + " " + comparison + " " + text
	case n < 14 && strings.HasPrefix(text, "2026-") && len(text) == len("2026-01-01"):
		return key + " " + comparison + " DATE " + text
	case n < 14 && strings.HasPrefix(text, "2026-"):
		return key + " " + comparison + " TIME " + text
	case n == 19:
		return key + " = 'absent value'"
	}
	return key + " = '" + value + "'"
}

func (q *Queries) heightBounds(key string, near int64) []string {
	span := pick(q.r, []int64{0, 3, 50, q.last})
	low, high := max(1, near-q.r.Int64N(span+1)), near+q.r.Int64N(span+1)
	// The Rust service refuses a bound at a block it has not indexed, so only a few go there.
	if q.live || q.r.IntN(10) > 0 {
		high = min(high, q.last)
	}
	switch n := q.r.IntN(5); {
	case n == 0:
		return []string{fmt.Sprintf("%s = %d", key, near)}
	case n == 1 && !q.live:
		return []string{fmt.Sprintf("%s >= %d", key, low)}
	case n == 2:
		return []string{fmt.Sprintf("%s < %d", key, high+1)}
	default:
		return []string{fmt.Sprintf("%s > %d", key, low-1), fmt.Sprintf("%s <= %d", key, high)}
	}
}

func (q *Queries) highest(height int64) string {
	if q.live {
		height = min(height, q.last)
	}
	return strconv.FormatInt(height, 10)
}

func (q *Queries) join(conditions []string) string {
	q.r.Shuffle(len(conditions), func(i, j int) { conditions[i], conditions[j] = conditions[j], conditions[i] })
	return strings.Join(conditions, " AND ")
}

// paging adds page, per_page and order_by, each left out in some calls.
func (q *Queries) paging(params map[string]any) map[string]any {
	if q.r.IntN(3) > 0 {
		params["per_page"] = strconv.Itoa(pick(q.r, []int{1, 2, 7, 30, 100, 101, 0}))
	}
	if q.r.IntN(2) == 0 {
		params["page"] = strconv.Itoa(pick(q.r, []int{1, 1, 1, 2, 3, 10}))
	}
	if order := pick(q.r, []string{"", "asc", "desc", "-"}); order != "-" {
		params["order_by"] = order
	}
	return params
}

func (q *Queries) txSearch() Request {
	class, conditions := q.txConditions()
	params := q.paging(map[string]any{"query": q.join(conditions)})
	if q.r.IntN(4) == 0 {
		params["prove"] = true
	}
	return Request{Class: class, Method: "tx_search", Params: params}
}

// txConditions draws the conditions of a transaction search and names its class.
func (q *Queries) txConditions() (class string, conditions []string) {
	hash, height, result := q.sampleTx()
	class = "tx_search"
	if q.r.IntN(5) > 0 {
		for range 1 + q.r.IntN(3) {
			if e, ok := q.sampleEvent(result.Events); ok {
				conditions = append(conditions, q.condition(e))
			}
		}
	}
	if q.r.IntN(5) == 0 {
		class = "tx_search hash"
		conditions = append(conditions, fmt.Sprintf("tx.hash = '%s'", hex.EncodeToString(hash)))
	}
	if len(conditions) == 0 || q.live || q.r.IntN(2) == 0 {
		if len(conditions) == 0 {
			class = "tx_search height"
		}
		conditions = append(conditions, q.heightBounds("tx.height", height)...)
	}
	return class, conditions
}

// polling asks for blocks after the newest one, as a client waiting for new
// transactions does. The answer is an empty page and not an error.
func (q *Queries) polling() Request {
	target := pick(q.r, []string{"tx", "block"})
	newest := q.last
	if q.live {
		newest += 1e9 // heights that the chain does not reach meanwhile
	}
	conditions := []string{pick(q.r, []string{
		fmt.Sprintf("%s.height > %d", target, newest), fmt.Sprintf("%s.height >= %d", target, newest+1),
		fmt.Sprintf("%s.height > %d", target, newest+1000),
		// An upper bound above the newest block changes nothing.
		fmt.Sprintf("%s.height > %d AND %s.height < %d", target, newest, target, newest+5000),
	})}
	if q.r.IntN(2) == 0 {
		conditions = append(conditions, map[string]string{"tx": "message.sender EXISTS", "block": "mint.amount > 0"}[target])
	}
	params := map[string]any{"query": q.join(conditions)}
	if order := pick(q.r, []string{"", "asc", "desc"}); order != "" {
		params["order_by"] = order
	}
	return Request{Class: target + "_search polling", Method: target + "_search", Params: params}
}

func (q *Queries) tx() Request {
	hash, _, _ := q.sampleTx()
	if q.r.IntN(8) == 0 {
		hash[0]++
	}
	return Request{Class: "tx", Method: "tx", Params: map[string]any{"hash": hash, "prove": q.r.IntN(2) == 0}}
}

// attributes builds the structured conditions that must all hold for one event.
func (q *Queries) attributes(e abci.Event) []map[string]any {
	var filters []map[string]any
	for range q.r.IntN(3) {
		a := pick(q.r, e.Attributes)
		filter := map[string]any{"key": a.Key}
		var text string
		switch n := q.r.IntN(6); {
		case n == 0:
			filter["exists"] = true
		case n < 4 && json.Unmarshal([]byte(a.Value), &text) == nil:
			filter["json_string_eq"] = text
		default:
			filter["eq"] = a.Value
		}
		filters = append(filters, filter)
	}
	return filters
}

func (q *Queries) txFilter() Request {
	hash, height, result := q.sampleTx()
	filter := map[string]any{}
	if q.r.IntN(8) == 0 {
		filter["hash"] = pick(q.r, []string{"", "0x"}) + hex.EncodeToString(hash)
	}
	var groups []map[string]any
	for range q.r.IntN(3) {
		if e, ok := q.sampleEvent(result.Events); ok {
			group := map[string]any{"type": e.Type}
			if attributes := q.attributes(e); attributes != nil {
				group["attributes"] = attributes
			}
			groups = append(groups, group)
		}
	}
	if groups != nil {
		filter["events"] = groups
	}
	if groups == nil || q.live || q.r.IntN(2) == 0 {
		filter["min_height"] = strconv.FormatInt(max(1, height-q.r.Int64N(30)), 10)
		filter["max_height"] = q.highest(height + q.r.Int64N(30))
	}
	return Request{Class: "tx_search filter", Method: "tx_search", Params: q.paging(map[string]any{"filter": filter})}
}

func (q *Queries) blockSearch() Request {
	height, events := q.chain.BlockEvents(q.r, q.last)
	var conditions []string
	if q.r.IntN(5) > 0 {
		for range 1 + q.r.IntN(2) {
			if e, ok := q.sampleEvent(events); ok {
				conditions = append(conditions, q.condition(e))
			}
		}
	}
	if len(conditions) == 0 || q.live || q.r.IntN(2) == 0 {
		conditions = append(conditions, q.heightBounds("block.height", height)...)
	}
	// Full blocks are large, so ask for small pages.
	params := q.paging(map[string]any{"query": q.join(conditions)})
	params["per_page"] = strconv.Itoa(1 + q.r.IntN(5))
	return Request{Class: "block_search", Method: "block_search", Params: params}
}

func (q *Queries) eventSearch() Request {
	_, height, result := q.sampleTx()
	events := result.Events
	if q.r.IntN(3) == 0 {
		_, response := q.chain.Body(height)
		events = response.Events
	}
	filter := map[string]any{}
	if e, ok := q.sampleEvent(events); ok {
		if q.r.IntN(4) > 0 {
			filter["type"] = e.Type
		}
		if attributes := q.attributes(e); attributes != nil {
			filter["attributes"] = attributes
		}
	}
	if q.r.IntN(3) == 0 {
		filter["phases"] = pick(q.r, [][]string{{"tx"}, {"begin_block"}, {"end_block"}, {"begin_block", "end_block"}, {}})
	}
	if q.r.IntN(2) == 0 {
		filter["min_height"] = strconv.FormatInt(max(1, height-q.r.Int64N(100)), 10)
	}
	if q.live || q.r.IntN(2) == 0 {
		filter["max_height"] = q.highest(height + q.r.Int64N(100))
	}
	params := map[string]any{"filter": filter}
	if q.r.IntN(3) > 0 {
		params["limit"] = strconv.Itoa(pick(q.r, []int{1, 3, 20, 50, 200}))
	}
	return Request{Class: "event_search", Method: "event_search", Params: params, Pages: 1 + q.r.IntN(4)}
}

func (q *Queries) invalid() Request {
	_, height, _ := q.sampleTx()
	valid := fmt.Sprintf("tx.height = %d", height)
	bound := ""
	if q.live {
		bound = fmt.Sprintf(" AND tx.height <= %d", q.last)
	}
	search := func(method, query string, extra ...string) Request {
		params := map[string]any{"query": query}
		for i := 0; i < len(extra); i += 2 {
			params[extra[i]] = extra[i+1]
		}
		return Request{Class: method + " invalid", Method: method, Params: params}
	}
	events := func(filter any, extra ...string) Request {
		params := map[string]any{"filter": filter}
		for i := 0; i < len(extra); i += 2 {
			params[extra[i]] = extra[i+1]
		}
		return Request{Class: "event_search invalid", Method: "event_search", Params: params}
	}
	return pick(q.r, []Request{
		search("tx_search", ""),
		search("tx_search", "tx.height ="),
		search("tx_search", "tx.height = 5 AND"),
		search("tx_search", "tx.height = 5 OR tx.height = 6"),
		search("tx_search", "tx.height = '5'"),
		search("tx_search", "tx.height = 1.5"),
		search("tx_search", "tx.height CONTAINS '1'"+bound),
		search("tx_search", "tx.height EXISTS"+bound),
		search("tx_search", "tx.height > 10 AND tx.height < 5"),
		search("tx_search", "tx.height > 9223372036854775808"),
		search("tx_search", "tx.hash = 'zz'"),
		search("tx_search", "tx.hash EXISTS"),
		search("tx_search", "tx.hash = 'aa' AND tx.hash = 'bb'"),
		search("tx_search", "wasm.step > 'text'"),
		search("tx_search", "wasm.step > 1 AND wasm.step < DATE 2026-01-01"),
		search("tx_search", "bad key = 1"),
		search("tx_search", strings.Repeat("a", 600)+" EXISTS"),
		search("tx_search", valid, "order_by", "sideways"),
		search("tx_search", valid, "page", "0"),
		search("tx_search", valid, "page", "99999"),
		search("tx_search", valid, "per_page", "-1"),
		search("tx_search", "tx.height = 99999999", "page", "1"),
		search("block_search", ""),
		search("block_search", "block.height = 'x'"),
		search("block_search", "block.height EXISTS"),
		search("block_search", "block.height > 5 AND block.height < 3"),
		search("block_search", "block.height = 99999999", "page", "2"),
		search("block_search", "block.height = 3", "order_by", "up"),
		{Class: "tx invalid", Method: "tx", Params: map[string]any{"hash": []byte{}}},
		{Class: "tx invalid", Method: "tx", Params: map[string]any{"hash": []byte{1, 2, 3}}},
		{Class: "tx_search invalid", Method: "tx_search", Params: map[string]any{}},
		{Class: "tx_search invalid", Method: "tx_search", Params: map[string]any{"filter": map[string]any{}}},
		{Class: "tx_search invalid", Method: "tx_search", Params: map[string]any{"query": valid, "filter": map[string]any{}}},
		{Class: "tx_search invalid", Method: "tx_search", Params: map[string]any{"filter": map[string]any{"hash": "aa"}}},
		{Class: "tx_search invalid", Method: "tx_search", Params: map[string]any{"filter": map[string]any{"events": []any{map[string]any{}}}}},
		{Class: "event_search invalid", Method: "event_search", Params: map[string]any{}},
		events(map[string]any{"min_height": "5", "max_height": "3"}),
		events(map[string]any{"min_height": "-1"}),
		events(map[string]any{"phases": []string{"middle"}}),
		events(map[string]any{"attributes": []any{map[string]any{"key": "a"}}}),
		events(map[string]any{"attributes": []any{map[string]any{"key": "", "exists": true}}}),
		events(map[string]any{"attributes": []any{map[string]any{"key": "a", "eq": "b", "exists": true}}}),
		events(map[string]any{}, "limit", "201"),
		events(map[string]any{}, "limit", "-1"),
		events(map[string]any{}, "cursor", "not a cursor"),
		events(map[string]any{"min_height": "99999999"}),
	})
}
