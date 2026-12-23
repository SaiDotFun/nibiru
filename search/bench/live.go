package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	rpchttp "github.com/NibiruChain/nibiru/v2/bft/rpc/client/http"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// loadWorkers is how many heights are read from the node at the same time.
const loadWorkers = 8

// eachHeight calls read for heights 1 to last, several at a time.
func eachHeight(ctx context.Context, last int64, read func(context.Context, int64) error) error {
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(loadWorkers)
	for height := int64(1); height <= last && ctx.Err() == nil; height++ {
		group.Go(func() error {
			if err := read(ctx, height); err != nil {
				return fmt.Errorf("height %d: %w", height, err)
			}
			return nil
		})
	}
	return group.Wait()
}

// recorded holds the blocks of a real chain, so that Queries can draw its
// operands from what happened there.
type recorded struct {
	txs     []types.Txs // both start at height 1
	results []*abci.ResponseFinalizeBlock
	// blockTypes are the sorted types of block events, with their heights.
	blockTypes []blockType
}

type blockType struct {
	name    string
	heights []int64
}

// index collects the types of block events.
func (c *recorded) index() {
	heights := make(map[string][]int64)
	for i, result := range c.results {
		height := int64(i + 1)
		for _, event := range result.Events {
			if seen := heights[event.Type]; len(seen) == 0 || seen[len(seen)-1] != height {
				heights[event.Type] = append(seen, height)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(heights)) {
		c.blockTypes = append(c.blockTypes, blockType{name, heights[name]})
	}
}

// BlockEvents picks a type, then a block that has it, then one such event. Rare
// types come up as often as common ones, and conditions drawn from the single
// event can all hold for it, as block_search requires.
func (c *recorded) BlockEvents(r *rand.Rand, last int64) (int64, []abci.Event) {
	if len(c.blockTypes) == 0 {
		return 1 + r.Int64N(last), nil
	}
	kind := pick(r, c.blockTypes)
	height := pick(r, kind.heights)
	var events []abci.Event
	for _, event := range c.results[height-1].Events {
		if event.Type == kind.name {
			events = append(events, event)
		}
	}
	return height, []abci.Event{pick(r, events)}
}

func (c *recorded) Body(height int64) (types.Txs, *abci.ResponseFinalizeBlock) {
	return c.txs[height-1], c.results[height-1]
}

// loadChain reads heights 1 to last from a node.
// shortcut: it keeps every block in memory, which suits a localnet. Read a
// sample of the heights before using it on a long chain.
func loadChain(ctx context.Context, address string, last int64) (*recorded, error) {
	client, err := rpchttp.New(address, "/websocket")
	if err != nil {
		return nil, err
	}
	chain := &recorded{txs: make([]types.Txs, last), results: make([]*abci.ResponseFinalizeBlock, last)}
	err = eachHeight(ctx, last, func(ctx context.Context, height int64) error {
		block, err := client.Block(ctx, &height)
		if err != nil {
			return err
		}
		results, err := client.BlockResults(ctx, &height)
		if err != nil {
			return err
		}
		if len(block.Block.Txs) != len(results.TxsResults) {
			return fmt.Errorf("%d transactions but %d results", len(block.Block.Txs), len(results.TxsResults))
		}
		chain.txs[height-1] = block.Block.Txs
		chain.results[height-1] = &abci.ResponseFinalizeBlock{Events: results.FinalizeBlockEvents, TxResults: results.TxsResults}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(chain.txs, func(txs types.Txs) bool { return len(txs) > 0 }) {
		return nil, fmt.Errorf("no transaction up to height %d, send some first", last)
	}
	chain.index()
	return chain, nil
}

// waitCovered waits until the service has indexed all blocks up to last.
func waitCovered(ctx context.Context, service, ethService *Client, last int64) error {
	for {
		ranges := coverage(service)
		if len(ranges) == 1 && ranges[0][0] == 1 && ranges[0][1] >= last {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the service covers %v and not 1 to %d", ranges, last)
		case <-time.After(100 * time.Millisecond):
		}
	}
	// The service fills its EVM index after the main one.
	for {
		reply, err := ethService.eth("eth_getBlockReceipts", hexHeight(last))
		if err == nil && !reply.isError() {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the service has no receipts of block %d: %v %v", last, reply.Body, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (r *Report) add(class string, mismatch *Mismatch, tally Tally, known bool) {
	if r.Tallies == nil {
		r.Tallies = make(map[string]*Tally)
	}
	sum := r.Tallies[class]
	if sum == nil {
		sum = &Tally{}
		r.Tallies[class] = sum
	}
	if known {
		tally.Different, tally.Known = tally.Different-1, tally.Known+1
		if mismatch.refused {
			r.Refused++
		}
	} else if mismatch != nil {
		r.Mismatches = append(r.Mismatches, mismatch)
	}
	r.Calls++
	sum.Calls, sum.Matched, sum.Errors = sum.Calls+tally.Calls, sum.Matched+tally.Matched, sum.Errors+tally.Errors
	sum.Different, sum.Known = sum.Different+tally.Different, sum.Known+tally.Known
}

// byMethod sums the classes of each method. A class is named after its method
// and may continue after a space.
func (r Report) byMethod() map[string]Tally {
	methods := make(map[string]Tally)
	for class, t := range r.Tallies {
		name, _, _ := strings.Cut(class, " ")
		sum := methods[name]
		methods[name] = Tally{
			Calls: sum.Calls + t.Calls, Matched: sum.Matched + t.Matched, Errors: sum.Errors + t.Errors,
			Different: sum.Different + t.Different, Known: sum.Known + t.Known,
		}
	}
	return methods
}

// requireMatches prints the counts of each method. It fails if one of names had
// fewer than least replies with content, since two empty servers also agree.
func (r Report) requireMatches(names []string, least int) error {
	methods := r.byMethod()
	for _, name := range names {
		methods[name] = methods[name] // list a method that was never called
	}
	var short []string
	for _, name := range slices.Sorted(maps.Keys(methods)) {
		t := methods[name]
		fmt.Printf("method %-26s %6d calls %6d with matches %6d errors %6d different %6d known\n", name, t.Calls, t.Matched, t.Errors, t.Different, t.Known)
		if t.Matched < least && slices.Contains(names, name) {
			short = append(short, fmt.Sprintf("%s %d", name, t.Matched))
		}
	}
	if short != nil {
		return fmt.Errorf("fewer than %d replies with matches: %s", least, strings.Join(short, ", "))
	}
	return nil
}

// pollsLast moves refused polls behind the other mismatches and counts them. A
// poll starts above the newest block, so its right answer is an empty page.
func (r *Report) pollsLast() (polls int) {
	isPoll := func(m *Mismatch) int {
		if m.refused && strings.HasSuffix(m.Request.Class, " polling") {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(r.Mismatches, func(a, b *Mismatch) int { return isPoll(a) - isPoll(b) })
	for _, m := range r.Mismatches {
		polls += isPoll(m)
	}
	return polls
}

var cosmosMethods = []string{"tx", "tx_search", "block_search", "event_search"}

// compareLive sends random searches with operands from chain to both servers.
func compareLive(a, b *Client, chain *recorded, calls, seeds int, report *Report) error {
	var mu sync.Mutex
	var group errgroup.Group
	last := int64(len(chain.txs))
	for seed := range seeds {
		group.Go(func() error {
			queries := NewQueries(Chain{}, last, uint64(seed+1))
			queries.chain, queries.live = chain, true
			for i := range calls {
				request := queries.Next()
				var tally Tally
				mismatch, err := Compare(a, b, request, i%2 == 1, &tally)
				if err != nil {
					return fmt.Errorf("request %d %+v: %w", i, request, err)
				}
				mu.Lock()
				report.add(request.Class, mismatch, tally, mismatch != nil && knownDifference(mismatch, last))
				mu.Unlock()
			}
			return nil
		})
	}
	return group.Wait()
}

// live compares a search service with a running node. The chain may grow
// meanwhile: all searches stay at or below a height that both have.
func live(args []string) error {
	flags := flag.NewFlagSet("live", flag.ExitOnError)
	nodeURL := flags.String("node", "http://127.0.0.1:26657", "RPC of the node")
	nodeEVM := flags.String("node-evm", "http://127.0.0.1:8545", "Ethereum RPC of the node")
	rust := flags.String("rust", "http://127.0.0.1:26659", "address of the search service")
	rustEVM := flags.String("rust-evm", "", "address of its Ethereum methods, if it differs")
	restNode := flags.String("rest-node", "", "REST address of a node with its own index")
	restForwarding := flags.String("rest-forwarding", "", "REST address of a node without index that forwards searches to the service")
	restOnly := flags.Bool("rest-only", false, "compare only the REST routes")
	calls := flags.Int("n", 700, "searches for each seed, and eth_getLogs calls")
	seeds := flags.Int("seeds", 4, "query seeds, compared at the same time")
	least := flags.Int("min", 20, "replies with matches that each method must have")
	tip := flags.Int("tip", 30, "new blocks to ask for as soon as the node has them")
	wait := flags.Duration("wait", 2*time.Minute, "time allowed for the service to index the node's blocks")
	_ = flags.Parse(args)
	if flags.NArg() != 0 {
		return errors.New("usage: searchbench live [flags]")
	}
	if (*restNode == "") != (*restForwarding == "") {
		return errors.New("-rest-node and -rest-forwarding belong together")
	}
	if *restOnly && *restNode == "" {
		return errors.New("-rest-only needs -rest-node and -rest-forwarding")
	}
	if *rustEVM == "" {
		*rustEVM = *rust
	}
	node, ethNode := NewClient(*nodeURL), NewClient(*nodeEVM)
	service, ethService := NewClient(*rust), NewClient(*rustEVM)

	last, err := server{node, ethNode}.height()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), *wait)
	defer cancel()
	if err := waitCovered(ctx, service, ethService, last); err != nil {
		return err
	}
	chain, err := loadChain(context.Background(), *nodeURL, last)
	if err != nil {
		return err
	}
	var report Report
	var methods []string
	if *restOnly {
		fmt.Printf("heights 1 to %d, only the REST routes\n", last)
	} else {
		eth, err := loadEth(context.Background(), ethNode, last)
		if err != nil {
			return err
		}
		fmt.Printf("heights 1 to %d: %s, %d types of block events\n", last, eth.summary(), len(chain.blockTypes))
		if err := compareLive(node, service, chain, *calls, *seeds, &report); err != nil {
			return err
		}
		if err := eth.compare(ethNode, ethService, *calls, &report); err != nil {
			return err
		}
		methods = slices.Concat(cosmosMethods, ethMethods)
	}
	if *restNode != "" {
		own, forwarding := NewClient(*restNode), NewClient(*restForwarding)
		restCtx, cancelRest := context.WithTimeout(context.Background(), *wait)
		defer cancelRest()
		if err := requireRest(restCtx, own, forwarding, last); err != nil {
			return err
		}
		if err := compareRest(own, forwarding, chain, *calls, *seeds, &report); err != nil {
			return err
		}
		methods = append(methods, "rest_txs", "rest_tx")
	}
	fmt.Printf("known differences: %d refused because a height is not indexed\n", report.Refused)
	fmt.Printf("eth_ errors with the same code and another text: %d\n", len(report.Reworded))
	for _, m := range report.Reworded {
		fmt.Printf("  %s %v\n    node: %v\n    rust: %v\n", m.Request.Method, m.Request.Params["params"], m.A, m.B)
	}
	fmt.Printf("other differences: %d, and %d refused polls that must be empty pages\n", len(report.Mismatches)-report.pollsLast(), report.pollsLast())
	compared := errors.Join(report.print(10), report.requireMatches(methods, *least))
	if *tip == 0 || *restOnly {
		return compared
	}
	return errors.Join(compared, compareTip(server{node, ethNode}, server{service, ethService}, *tip, *wait))
}
