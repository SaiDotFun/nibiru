package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// tipMethods take an upper height, as a client that pages by height sends it.
var tipMethods = []string{"tx_search", "block_search", "event_search", "eth_getLogs"}

const (
	// tipSpan is the number of heights before the bound that a request covers.
	tipSpan = 9
	// tipLeast is how often each method must meet a newest block that has
	// matches. In any other block a missing one does not show.
	tipLeast = 3
)

// server is the node or the search service.
type server struct{ cosmos, eth *Client }

func (s server) height() (int64, error) {
	status, err := s.cosmos.Post("status", map[string]any{})
	if err != nil {
		return 0, err
	}
	info, _ := status.result("sync_info").(map[string]any)
	height, err := strconv.ParseInt(fmt.Sprint(info["latest_block_height"]), 10, 64)
	if err != nil || height < 1 {
		return 0, fmt.Errorf("the node has no block: %v", status.Body)
	}
	return height, nil
}

// covered returns the highest height of the service's index and of its EVM
// index.
func (s server) covered() (cosmos, eth int64, err error) {
	reply, err := s.cosmos.Get("coverage", nil)
	if err != nil {
		return 0, 0, err
	}
	if reply.isError() {
		return 0, 0, fmt.Errorf("coverage: %v", reply.Body)
	}
	top := func(name string) (height int64) {
		ranges, _ := reply.result(name).([]any)
		if len(ranges) > 0 {
			last, _ := ranges[len(ranges)-1].(map[string]any)
			height, _ = strconv.ParseInt(fmt.Sprint(last["max_height"]), 10, 64)
		}
		return height
	}
	return top("coverage"), top("evm_coverage"), nil
}

// upTo asks for everything from low to upper.
func (s server) upTo(method string, low, upper int64) (Response, error) {
	switch method {
	case "tx_search", "block_search":
		name := strings.TrimSuffix(method, "_search") + ".height"
		query := fmt.Sprintf("%s >= %d AND %s <= %d", name, low, name, upper)
		return s.cosmos.Post(method, map[string]any{"query": query, "per_page": "100", "order_by": "asc"})
	case "event_search":
		filter := map[string]any{"min_height": strconv.FormatInt(low, 10), "max_height": strconv.FormatInt(upper, 10)}
		return s.cosmos.Post(method, map[string]any{"filter": filter, "limit": "200"})
	default:
		return s.eth.eth(method, map[string]any{"fromBlock": hexHeight(low), "toBlock": hexHeight(upper)})
	}
}

// tipAnswer is what the service said about a block that was just made.
type tipAnswer struct {
	method string
	// newest is the node's height before the request.
	newest, bound int64
	// covered is the highest height the service had indexed just before a
	// request with a bound above newest, and at the same time as any other.
	covered int64
	reply   Response
}

func (a tipAnswer) low() int64 { return max(1, a.bound-tipSpan) }

// need is the height up to which a complete answer reaches.
func (a tipAnswer) need() int64 { return min(a.bound, a.newest) }

// askAtTip sends every method at once with the node's height as upper bound,
// and then with the next height.
func askAtTip(service server, newest int64) ([]tipAnswer, error) {
	answers := make([]tipAnswer, 2*len(tipMethods))
	for _, bound := range []int64{newest, newest + 1} {
		var cosmos, eth int64
		if bound > newest {
			var err error
			if cosmos, eth, err = service.covered(); err != nil {
				return nil, err
			}
		}
		var group errgroup.Group
		for i, method := range tipMethods {
			a := &answers[int(bound-newest)*len(tipMethods)+i]
			*a = tipAnswer{method: method, newest: newest, bound: bound}
			group.Go(func() (err error) {
				a.reply, err = service.upTo(a.method, a.low(), a.bound)
				return err
			})
		}
		if bound == newest {
			// Not before the requests, which would come later then.
			group.Go(func() (err error) {
				cosmos, eth, err = service.covered()
				return err
			})
		}
		if err := group.Wait(); err != nil {
			return nil, err
		}
		for i := range answers {
			if a := &answers[i]; a.bound == bound {
				a.covered = cosmos
				if a.method == "eth_getLogs" {
					a.covered = eth
				}
			}
		}
	}
	return answers, nil
}

// The kinds of answers, in the order they are printed.
const (
	complete = "complete" // every match that the node had when asked
	refused  = "refused"  // an error that says which heights are not indexed
	declared = "declared" // event_search lists the shorter range it searched
	behind   = "behind"   // every match up to what was indexed, for H+1 only
	short    = "short"    // matches are missing and nothing says so
	wrong    = "wrong"    // anything else
)

// tipJudge compares answers with the node, once it has all the blocks.
type tipJudge struct {
	node  server
	cache map[string]Response
}

func (j *tipJudge) truth(method string, low, upper int64) (Response, error) {
	key := fmt.Sprint(method, low, "-", upper)
	if reply, ok := j.cache[key]; ok {
		return reply, nil
	}
	reply, err := j.node.upTo(method, low, upper)
	if err == nil && reply.isError() {
		err = fmt.Errorf("node: %s %d to %d: %v", method, low, upper, reply.Body)
	}
	if err == nil {
		j.cache[key] = reply
	}
	return reply, err
}

// sameAnswer ignores the cursor, which contains the bound of the request.
func sameAnswer(a, b Response) bool {
	plain := func(r Response) any {
		body, _ := r.Body.(map[string]any)
		result, ok := body["result"].(map[string]any)
		if !ok {
			return r.Body
		}
		body, result = maps.Clone(body), maps.Clone(result)
		delete(result, "next_cursor")
		body["result"] = result
		return body
	}
	_, _, _, differs := firstDifference("", plain(a), plain(b))
	return a.Status == b.Status && !differs
}

// verdict is the kind of an answer, and the height it is complete to. telling
// means that the block at need has matches, so that leaving it out would show.
type verdict struct {
	kind    string
	upTo    int64
	telling bool
}

func (j *tipJudge) judge(a tipAnswer) (v verdict, err error) {
	full, err := j.truth(a.method, a.low(), a.need())
	if err != nil {
		return v, err
	}
	v.telling = true
	if a.need() > a.low() {
		before, err := j.truth(a.method, a.low(), a.need()-1)
		if err != nil {
			return v, err
		}
		v.telling = !sameAnswer(full, before)
	}

	if a.reply.isError() {
		v.kind = wrong
		if strings.Contains(fmt.Sprint(a.reply.Body), "not indexed") {
			v.kind = refused
		}
		return v, nil
	}
	// A block without matches does not show, so take the highest height that
	// explains the answer. A block made after the height was read may be in it.
	v.upTo = a.low() - 1
	for upper := a.bound; upper >= a.low(); upper-- {
		want, err := j.truth(a.method, a.low(), upper)
		if err != nil {
			return v, err
		}
		if sameAnswer(want, a.reply) {
			v.upTo = upper
			break
		}
	}
	explained := v.upTo >= a.low() || isEmpty(a)
	switch {
	case !explained:
		v.kind = wrong
	case v.upTo >= a.need():
		v.kind = complete
	case a.bound > a.newest && v.upTo >= a.covered:
		v.kind = behind
	case a.bound == a.newest && a.method == "event_search":
		v.kind = declared // its coverage was compared too
	default:
		v.kind = short
	}
	return v, nil
}

// isEmpty reports an answer without matches, and for event_search without any
// height that was searched.
func isEmpty(a tipAnswer) bool {
	body, _ := a.reply.Body.(map[string]any)
	none := func(v any) bool {
		list, ok := v.([]any)
		return ok && len(list) == 0
	}
	switch a.method {
	case "event_search":
		return none(a.reply.result("events")) && none(a.reply.result("coverage"))
	case "eth_getLogs":
		return none(body["result"])
	default:
		return a.reply.result("total_count") == "0"
	}
}

// tipCount counts the answers of one method and bound.
type tipCount struct {
	kinds   map[string]int
	telling int
}

// tipReport prints the counts. It fails on a short or wrong answer, and if a
// method met too few blocks in which a short answer would show.
func tipReport(counts map[string]*tipCount) error {
	bad, telling := 0, make(map[string]int)
	for _, method := range tipMethods {
		for _, bound := range []string{"H", "H+1"} {
			c := counts[method+" "+bound]
			if c == nil {
				c = &tipCount{}
			}
			fmt.Printf("tip %-12s up to %-3s", method, bound)
			for _, kind := range []string{complete, refused, declared, behind, short, wrong} {
				fmt.Printf(" %4d %s", c.kinds[kind], kind)
			}
			fmt.Printf(", %d with matches in the newest block\n", c.telling)
			bad += c.kinds[short] + c.kinds[wrong]
			telling[method] += c.telling
		}
	}
	var errs []error
	if bad > 0 {
		errs = append(errs, fmt.Errorf("%d answers about the newest blocks are short or wrong", bad))
	}
	for _, method := range slices.Sorted(maps.Keys(telling)) {
		if telling[method] < tipLeast {
			errs = append(errs, fmt.Errorf("%s met %d newest blocks with matches and needs %d, send transactions meanwhile", method, telling[method], tipLeast))
		}
	}
	return errors.Join(errs...)
}

// compareTip acts as a client that pages by height. Each time the node has a new
// block it asks the service up to that block, and up to the next one. When both
// have indexed all of them, it checks what the service said.
func compareTip(node, service server, rounds int, wait time.Duration) error {
	var answers []tipAnswer
	last, err := node.height()
	if err != nil {
		return err
	}
	for deadline := time.Now().Add(wait); rounds > 0; {
		height, err := node.height()
		if err != nil {
			return err
		}
		if height == last {
			if time.Now().After(deadline) {
				return fmt.Errorf("the node made no block after %d within %s", last, wait)
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		asked, err := askAtTip(service, height)
		if err != nil {
			return fmt.Errorf("service at height %d: %w", height, err)
		}
		answers = append(answers, asked...)
		last, deadline = height, time.Now().Add(wait)
		rounds--
	}

	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for bound := last + 1; ; time.Sleep(100 * time.Millisecond) {
		// The node indexes a block shortly after it is made.
		if height, err := node.height(); err != nil {
			return err
		} else if height > bound+1 {
			if err := waitCovered(ctx, service.cosmos, service.eth, bound); err != nil {
				return err
			}
			break
		}
		if ctx.Err() != nil {
			return fmt.Errorf("the node did not pass height %d within %s", bound+1, wait)
		}
	}

	judge, counts := &tipJudge{node, make(map[string]Response)}, make(map[string]*tipCount)
	examples := 0
	var gaps []int64
	for _, a := range answers {
		v, err := judge.judge(a)
		if err != nil {
			return err
		}
		key := a.method + " H"
		if a.bound > a.newest {
			key += "+1"
		}
		if counts[key] == nil {
			counts[key] = &tipCount{kinds: make(map[string]int)}
		}
		counts[key].kinds[v.kind]++
		if v.telling {
			counts[key].telling++
		}
		// Every block shows in block_search, also one without transactions.
		if a.method == "block_search" && a.bound > a.newest && (v.kind == complete || v.kind == behind) {
			gaps = append(gaps, max(0, a.newest-v.upTo))
		}
		if (v.kind == short || v.kind == wrong) && examples < 5 {
			examples++
			fmt.Printf("%s: %s from %d to %d, node at %d, index at %d: %.300s\n", v.kind, a.method, a.low(), a.bound, a.newest, a.covered, fmt.Sprint(a.reply.Body))
		}
	}
	if len(gaps) > 0 {
		slices.Sort(gaps)
		fmt.Printf("tip answers up to H+1 end behind H by %d, %d, %d blocks (minimum, median, maximum of %d block_search answers)\n", gaps[0], gaps[len(gaps)/2], gaps[len(gaps)-1], len(gaps))
	}
	return tipReport(counts)
}
