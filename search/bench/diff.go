package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client calls one RPC server.
type Client struct {
	URL  string
	http http.Client
}

func NewClient(address string) *Client {
	return &Client{strings.TrimSuffix(address, "/"), http.Client{Timeout: 5 * time.Minute}}
}

// Response is a decoded reply. A body that is not JSON is kept as a string.
type Response struct {
	Status int
	Body   any
}

func (c *Client) send(request *http.Request) (Response, error) {
	reply, err := c.http.Do(request)
	if err != nil {
		return Response{}, err
	}
	defer reply.Body.Close()
	data, err := io.ReadAll(reply.Body)
	if err != nil {
		return Response{}, err
	}
	response := Response{Status: reply.StatusCode}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(&response.Body) != nil {
		response.Body = string(data)
	}
	return response, nil
}

// Post sends a JSON-RPC request.
func (c *Client) Post(method string, params map[string]any) (Response, error) {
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

// Get sends the same call as query parameters.
func (c *Client) Get(method string, params map[string]any) (Response, error) {
	values := url.Values{}
	for key, value := range params {
		switch v := value.(type) {
		case []byte:
			values.Set(key, "0x"+hex.EncodeToString(v))
		case bool:
			values.Set(key, fmt.Sprint(v))
		case string:
			if key == "page" || key == "per_page" || key == "limit" {
				values.Set(key, v)
				continue
			}
			quoted, _ := json.Marshal(v)
			values.Set(key, string(quoted))
		default:
			encoded, err := json.Marshal(v)
			if err != nil {
				return Response{}, err
			}
			values.Set(key, string(encoded))
		}
	}
	request, err := http.NewRequest(http.MethodGet, c.URL+"/"+method+"?"+values.Encode(), nil)
	if err != nil {
		return Response{}, err
	}
	return c.send(request)
}

// result returns result.name of a successful reply.
func (r Response) result(name string) any {
	body, _ := r.Body.(map[string]any)
	result, _ := body["result"].(map[string]any)
	return result[name]
}

func (r Response) isError() bool {
	body, ok := r.Body.(map[string]any)
	return !ok || body["error"] != nil
}

func (r Response) matches() int {
	for _, name := range []string{"txs", "blocks", "events"} {
		if list, ok := r.result(name).([]any); ok {
			return len(list)
		}
	}
	if r.result("hash") != nil {
		return 1
	}
	return 0
}

// firstDifference returns the path and both values where a and b diverge.
func firstDifference(path string, a, b any) (string, any, any, bool) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return path, a, b, true
		}
		keys := slices.Collect(maps.Keys(x))
		for key := range y {
			if _, ok := x[key]; !ok {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		for _, key := range keys {
			left, inLeft := x[key]
			right, inRight := y[key]
			if inLeft != inRight {
				return path + "." + key, presence(left, inLeft), presence(right, inRight), true
			}
			if p, l, r, differs := firstDifference(path+"."+key, left, right); differs {
				return p, l, r, true
			}
		}
		return "", nil, nil, false
	case []any:
		y, ok := b.([]any)
		if !ok {
			return path, a, b, true
		}
		for i := range min(len(x), len(y)) {
			if p, l, r, differs := firstDifference(fmt.Sprintf("%s[%d]", path, i), x[i], y[i]); differs {
				return p, l, r, true
			}
		}
		if len(x) != len(y) {
			return path + ".length", len(x), len(y), true
		}
		return "", nil, nil, false
	default:
		// Lists and objects are not comparable with ==.
		switch b.(type) {
		case map[string]any, []any:
			return path, a, b, true
		}
		return path, a, b, a != b
	}
}

func presence(value any, present bool) any {
	if !present {
		return "(absent)"
	}
	return value
}

// Mismatch is one call that two servers answered differently.
type Mismatch struct {
	Request Request `json:"request"`
	Via     string  `json:"via"`
	Page    int     `json:"page"`
	Path    string  `json:"path"`
	A       any     `json:"a"`
	B       any     `json:"b"`
	// refused is set if server B answered that it has not indexed the heights.
	refused bool
}

// Tally counts the replies of server A in one class. Matched and Errors show
// whether the class exercised anything.
type Tally struct {
	Calls, Matched, Errors, Different int
	// Known counts mismatches that knownDifference accepts.
	Known int
}

// Compare sends one request to both servers and returns the first difference.
func Compare(a, b *Client, request Request, get bool, tally *Tally) (*Mismatch, error) {
	via, callA, callB := "POST", a.Post, b.Post
	if get {
		via, callA, callB = "GET", a.Get, b.Get
	}
	paramsA, paramsB := maps.Clone(request.Params), maps.Clone(request.Params)
	for page := 1; ; page++ {
		left, err := callA(request.Method, paramsA)
		if err != nil {
			return nil, fmt.Errorf("server A: %w", err)
		}
		right, err := callB(request.Method, paramsB)
		if err != nil {
			return nil, fmt.Errorf("server B: %w", err)
		}
		tally.Calls++
		if left.isError() {
			tally.Errors++
		} else if left.matches() > 0 {
			tally.Matched++
		}
		refused := right.isError() && strings.Contains(fmt.Sprint(right.Body), "not indexed")
		if left.Status != right.Status {
			tally.Different++
			return &Mismatch{request, via, page, "HTTP status", left.Status, right.Status, refused}, nil
		}
		if path, l, r, differs := firstDifference("", left.Body, right.Body); differs {
			tally.Different++
			return &Mismatch{request, via, page, path, l, r, refused}, nil
		}
		cursor := left.result("next_cursor")
		if cursor == nil || page >= request.Pages {
			return nil, nil
		}
		// Cursors are equal here. Each server must also accept them.
		paramsA["cursor"], paramsB["cursor"] = cursor, cursor
	}
}

var (
	quotedText  = regexp.MustCompile(`'[^']*'`)
	slashRange  = regexp.MustCompile(`[^\s'<>=]*/[^\s'<>=]*\s*(<|>|=\s*(DATE|TIME|\d+\.\d))`)
	heightBound = regexp.MustCompile(`(?:^|\s)(tx|block)\.height\s*(<=|>=|=|<|>)\s*(\d+)`)
)

// knownDifference accepts two decisions about the Rust service. It finds the
// matches of a range on an attribute whose name has a slash, where Go returns
// nothing because its index keys use the slash as a separator. And it refuses
// a search that names heights it has not indexed, where Go answers from the
// blocks it has.
func knownDifference(m *Mismatch, last int64) bool {
	query, _ := m.Request.Params["query"].(string)
	query = quotedText.ReplaceAllString(query, "''")
	if m.Request.Method == "tx_search" && slashRange.MatchString(query) {
		return true
	}
	if m.Request.Method == "tx" {
		return m.refused && refusedLookup(m, last)
	}
	return m.refused && namesUnindexedHeight(m.Request, query, last)
}

var unindexedHeights = regexp.MustCompile(`heights (\d+)\.\.=\d+ are not indexed, the last indexed height is (\d+)`)

// refusedLookup accepts that the service does not call a transaction unknown
// while a block above its index could hold it. The node must not have it
// either: every block up to last is indexed, so the service has to find a
// transaction that the node finds.
func refusedLookup(m *Mismatch, last int64) bool {
	node, _ := m.A.(string)
	service, _ := m.B.(string)
	heights := unindexedHeights.FindStringSubmatch(service)
	if heights == nil || !strings.HasPrefix(node, "tx (") || !strings.HasSuffix(node, ") not found") {
		return false
	}
	from, errFrom := strconv.ParseInt(heights[1], 10, 64)
	indexed, errIndexed := strconv.ParseInt(heights[2], 10, 64)
	return errFrom == nil && errIndexed == nil && from > indexed && from > last
}

// namesUnindexedHeight reports a search for exactly one height above the last
// indexed one, or with its upper bound at the newest block, which is one above
// it. A higher upper bound means every indexed block, and a lower bound alone
// names no height, so there the servers must agree.
func namesUnindexedHeight(request Request, query string, last int64) bool {
	const open = math.MaxInt64
	from, to, above := int64(1), int64(open), false
	bound := func(op, digits string) {
		height, err := strconv.ParseInt(digits, 10, 64)
		if err != nil {
			height = open // more digits than a height can have
		}
		switch op {
		case ">":
			from = max(from, min(height, open-1)+1)
		case ">=":
			from = max(from, height)
		case "<":
			to = min(to, height-1)
		case "<=":
			to = min(to, height)
		case "=":
			from, to, above = max(from, height), min(to, height), above || height > last
		}
	}
	for _, match := range heightBound.FindAllStringSubmatch(query, -1) {
		if match[1]+"_search" == request.Method {
			bound(match[2], match[3])
		}
	}
	fields, _ := request.Params["filter"].(map[string]any)
	if lowest, ok := fields["min_height"].(string); ok {
		bound(">=", lowest)
	}
	if highest, ok := fields["max_height"].(string); ok {
		bound("<=", highest)
	}
	return from <= to && (above || to == last+1)
}

// Report collects the outcome of many requests.
type Report struct {
	Calls      int
	Tallies    map[string]*Tally
	Mismatches []*Mismatch
	// Refused counts the known differences where the service refused heights
	// that it has not indexed.
	Refused int
	// Reworded holds the eth_ requests that both servers refused with the same
	// code and different messages. They do not count as different.
	Reworded []*Mismatch
}

func compareRequests(a, b *Client, queries *Queries, calls int) (Report, error) {
	report := Report{Calls: calls, Tallies: make(map[string]*Tally)}
	for i := range calls {
		request := queries.Next()
		tally := report.Tallies[request.Class]
		if tally == nil {
			tally = &Tally{}
			report.Tallies[request.Class] = tally
		}
		mismatch, err := Compare(a, b, request, i%2 == 1, tally)
		if err != nil {
			return report, fmt.Errorf("request %d %+v: %w", i, request, err)
		}
		if mismatch != nil && knownDifference(mismatch, queries.last) {
			tally.Different--
			tally.Known++
			continue
		}
		if mismatch != nil {
			report.Mismatches = append(report.Mismatches, mismatch)
		}
	}
	return report, nil
}

// compareSeeds runs one query sequence for each seed at the same time.
func compareSeeds(a, b *Client, chain Chain, blocks int64, calls, seeds int) error {
	reports, failures := make([]Report, seeds), make([]error, seeds)
	var workers sync.WaitGroup
	for i := range seeds {
		workers.Go(func() {
			reports[i], failures[i] = compareRequests(a, b, NewQueries(chain, blocks, uint64(i+1)), calls)
		})
	}
	workers.Wait()
	if err := errors.Join(failures...); err != nil {
		return err
	}
	all := Report{Tallies: make(map[string]*Tally)}
	for _, report := range reports {
		all.Calls += report.Calls
		all.Mismatches = append(all.Mismatches, report.Mismatches...)
		for class, t := range report.Tallies {
			sum := all.Tallies[class]
			if sum == nil {
				sum = &Tally{}
				all.Tallies[class] = sum
			}
			sum.Calls, sum.Matched = sum.Calls+t.Calls, sum.Matched+t.Matched
			sum.Errors, sum.Different, sum.Known = sum.Errors+t.Errors, sum.Different+t.Different, sum.Known+t.Known
		}
	}
	return all.print(10)
}

// print writes the first mismatches and a summary. It fails if replies differ.
func (r Report) print(show int) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	paths := make(map[string]int)
	for i, mismatch := range r.Mismatches {
		paths[mismatch.Request.Class+" at "+mismatch.Path]++
		if i < show {
			if err := encoder.Encode(mismatch); err != nil {
				return err
			}
		}
	}
	for _, class := range slices.Sorted(maps.Keys(r.Tallies)) {
		t := r.Tallies[class]
		fmt.Printf("%-24s %6d calls %6d with matches %6d errors %6d different %6d known\n", class, t.Calls, t.Matched, t.Errors, t.Different, t.Known)
	}
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		fmt.Printf("%6d  %s\n", paths[path], path)
	}
	if len(r.Mismatches) > 0 {
		return fmt.Errorf("%d of %d requests differ", len(r.Mismatches), r.Calls)
	}
	fmt.Printf("all %d requests agree\n", r.Calls)
	return nil
}
