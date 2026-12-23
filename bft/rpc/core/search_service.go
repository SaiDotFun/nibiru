package core

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/NibiruChain/nibiru/v2/bft/libs/bytes"
	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	jsonrpc "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/state/indexer"
	blockidxnull "github.com/NibiruChain/nibiru/v2/bft/state/indexer/block/null"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex/null"
)

const (
	searchServiceTimeout = 5 * time.Second
	// The coverage check reads no blocks. A service that hangs fails it early, so
	// the node has time left to answer.
	searchCoverageTimeout = time.Second
	// Searches that the node answers at the same time in place of the service,
	// and how long a request waits for one of these places.
	maxSearchFallbacks = 4
	searchFallbackWait = time.Second
	// Blocks that the service may be behind the node. One that stopped following
	// the chain would keep returning a transaction at an inclusion that a later
	// block replaced.
	maxSearchLag = 30
	// The service indexes a block after the node commits it, over RPC only once
	// the node stores the next one. Searches wait this long for a new height,
	// counted from the first search that needs it.
	searchCatchUp     = 500 * time.Millisecond
	searchCatchUpPoll = 20 * time.Millisecond
)

var errSearchDisabled = errors.New("indexing is disabled")

// SearchService answers searches from one index outside the node. The URL must
// not spread requests over several services, whose coverage can differ. The
// node's own indexes answer when the service fails or does not cover the chain.
// All RPC environments of a node share one SearchService, and with it the limit
// on these fallbacks.
type SearchService struct {
	client    *jsonrpc.Client
	fallbacks chan struct{}

	mu       sync.Mutex
	newest   int64     // highest committed height that a search needed
	deadline time.Time // when searches stop waiting for newest
}

// NewSearchService returns a client of the JSON-RPC service at the URL.
func NewSearchService(url string) (*SearchService, error) {
	client, err := jsonrpc.New(url)
	if err != nil {
		return nil, err
	}
	return &SearchService{client: client, fallbacks: make(chan struct{}, maxSearchFallbacks)}, nil
}

func (s *SearchService) call(ctx context.Context, method string, params map[string]any, result any) error {
	_, err := s.client.Call(ctx, method, params, result)
	var rpcErr *rpctypes.RPCError
	if errors.As(err, &rpcErr) && rpcErr.Data != "" {
		return errors.New(rpcErr.Data)
	}
	return err
}

// catchUpDeadline returns when to stop waiting for a committed height. All
// searches share it, so a service that stays behind delays only the first ones.
func (s *SearchService) catchUpDeadline(height int64) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if height > s.newest {
		s.newest, s.deadline = height, time.Now().Add(searchCatchUp)
	}
	return s.deadline
}

// heightRange holds the inclusive height bounds of a search. Zero means no bound.
type heightRange struct{ min, max int64 }

// requireCoverage fails unless the service follows the same chain as the node and
// has indexed every height from lowest to highest, without a hole up to its last
// block. Otherwise a search would be wrong, and its result would not show it. A
// service that lacks only the newest heights has until the deadline. If highest
// is zero, any last height will do. The result is that last height.
func (env *Environment) requireCoverage(ctx context.Context, state sm.State, lowest, highest int64, deadline time.Time) (int64, error) {
	for {
		var indexed struct {
			ChainID     string                    `json:"chain_id"`
			HighestHash bytes.HexBytes            `json:"highest_hash"`
			Coverage    []eventsearch.HeightRange `json:"coverage"`
		}
		if err := env.SearchService.call(ctx, "coverage", nil, &indexed); err != nil {
			return 0, err
		}
		if indexed.ChainID != state.ChainID {
			return 0, fmt.Errorf("the search service follows chain %q, not %q", indexed.ChainID, state.ChainID)
		}
		// Only the last range counts. A hole after an earlier one can hold a later
		// inclusion of a transaction, however new the last block is.
		var last eventsearch.HeightRange
		if n := len(indexed.Coverage); n > 0 {
			last = indexed.Coverage[n-1]
		}
		behind := last.MinHeight > 0 && last.MinHeight <= lowest
		if behind && last.MaxHeight >= highest {
			meta := env.BlockStore.LoadBlockMeta(last.MaxHeight)
			if meta == nil || meta.BlockID.Hash.String() != indexed.HighestHash.String() {
				return 0, fmt.Errorf("the node does not have the search service's block at height %d", last.MaxHeight)
			}
			if last.MaxHeight < state.LastBlockHeight-maxSearchLag {
				return 0, fmt.Errorf("the search service is at height %d, too far behind %d", last.MaxHeight, state.LastBlockHeight)
			}
			return last.MaxHeight, nil
		}
		if !behind || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-time.After(searchCatchUpPoll):
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if highest == 0 {
		highest = state.LastBlockHeight
	}
	return 0, fmt.Errorf("the search service has not indexed all heights from %d to %d", lowest, highest)
}

// search asks the search service first, if there is one, and otherwise runs
// local. The service must cover the heights of the search. params returns the
// arguments for a search that ends at the given height, the last one that both
// the node and the service have. The finish step
// completes a result of the service, and its error also leads to local.
//
// A transaction included twice counts only at its last inclusion. If that one is
// above the heights of the search and the service has not indexed it yet, the
// service still returns the older one, as the node did at that height. If the
// service passes the node during a search, it can leave the older one out early.
func search[T any](
	ctx context.Context,
	env *Environment,
	method string,
	heights heightRange,
	params func(height int64) map[string]any,
	finish func(*T) error,
	local func() (*T, error),
) (*T, error) {
	service := env.SearchService
	if service == nil {
		return local()
	}
	result, serviceErr := askService(ctx, env, method, heights, params, finish)
	if serviceErr == nil {
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The service counted the matches and words this error as validatePage does, so
	// a second search would only repeat it.
	if strings.HasPrefix(serviceErr.Error(), pageErrorPrefix) {
		return nil, serviceErr
	}
	// Any other wrong request also ends here, so that the node words its error.
	env.Logger.Info("search service did not answer, using the node's index", "method", method, "err", serviceErr)

	wait := time.NewTimer(searchFallbackWait)
	defer wait.Stop()
	select {
	case service.fallbacks <- struct{}{}:
		defer func() { <-service.fallbacks }()
	case <-wait.C:
		return nil, errors.New("too many searches are running, try again")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	result, err := local()
	if errors.Is(err, errSearchDisabled) {
		return nil, serviceErr
	}
	return result, err
}

// lacksIndex tells whether the node has turned off the index for the method.
func (env *Environment) lacksIndex(method string) bool {
	switch method {
	case "block_search":
		_, off := env.BlockIndexer.(*blockidxnull.BlockerIndexer)
		return off
	case "event_search":
		return env.EventIndex == nil
	default:
		_, off := env.TxIndexer.(*null.TxIndex)
		return off
	}
}

func askService[T any](
	ctx context.Context,
	env *Environment,
	method string,
	heights heightRange,
	params func(height int64) map[string]any,
	finish func(*T) error,
) (*T, error) {
	ctx, cancel := context.WithTimeout(ctx, searchServiceTimeout)
	defer cancel()
	state, err := env.StateStore.Load()
	if err != nil {
		return nil, err
	}
	// The node's index can hold heights below its lowest block, so only the search
	// itself or the start of the chain limits the range.
	lowest, highest := max(heights.min, state.InitialHeight, 1), state.LastBlockHeight
	var deadline time.Time
	switch {
	case heights.max > 0 && heights.max < highest:
		highest = heights.max
	case heights.max == 0 && env.lacksIndex(method):
		// Nothing else can answer, so the search ends where the service does.
		highest = 0
	default:
		deadline = env.SearchService.catchUpDeadline(highest)
	}
	if highest > 0 {
		lowest = min(lowest, highest)
	}
	coverageCtx, cancelCoverage := context.WithTimeout(ctx, searchCoverageTimeout)
	defer cancelCoverage()
	indexed, err := env.requireCoverage(coverageCtx, state, lowest, highest, deadline)
	if err != nil {
		return nil, err
	}
	result := new(T)
	if err := env.SearchService.call(ctx, method, params(min(indexed, state.LastBlockHeight)), result); err != nil {
		return nil, err
	}
	return result, finish(result)
}

// queryHeights returns the bounds that a query sets on the height key. The node
// parses the query itself, since the service receives a longer text and would
// describe a syntax error differently.
func queryHeights(text, heightKey string) (heightRange, error) {
	if len(text) > maxQueryLength {
		return heightRange{}, errors.New("maximum query length exceeded")
	}
	q, err := cmtquery.New(text)
	if err != nil {
		return heightRange{}, err
	}
	conditions, err := q.ConditionsWithExactDecimals()
	if err != nil {
		return heightRange{}, nil // the search reports it
	}
	_, found, err := indexer.ExtractHeightFilter(conditions, heightKey)
	if err != nil {
		return heightRange{}, nil // the search reports it
	}
	bound := func(value any) int64 {
		height, ok := value.(*big.Int)
		if !ok || !height.IsInt64() {
			return 0
		}
		return max(0, height.Int64())
	}
	return heightRange{bound(found.LowerBound), bound(found.UpperBound)}, nil
}

// limitQuery ends a search at the height, so that every page, total and block
// belongs to the part of the chain that the node has.
func limitQuery(text, heightKey string, heights heightRange, height int64) string {
	if heights.max > 0 && heights.max <= height {
		return text
	}
	return fmt.Sprintf("%s AND %s <= %d", text, heightKey, height)
}

// orEmpty undoes the JSON decoder's change of an empty list to nil, which the
// node would write as null.
func orEmpty[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
