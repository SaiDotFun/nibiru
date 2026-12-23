package core

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	jsonrpc "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/state/indexer"
)

const (
	searchServiceTimeout = 5 * time.Second
	// Searches that the node answers at the same time in place of the service,
	// and how long a request waits for one of these places.
	maxSearchFallbacks = 4
	searchFallbackWait = time.Second
	// The service receives a block just after the node commits it. Searches wait
	// this long for a new height, counted from the first search that needs it.
	searchCatchUp     = 500 * time.Millisecond
	searchCatchUpPoll = 20 * time.Millisecond
)

var errSearchDisabled = errors.New("indexing is disabled")

// SearchService answers searches from an index outside the node. The node's own
// indexes answer when the service fails or does not cover the chain. All RPC
// environments of a node share one SearchService, and with it the limit on
// these fallbacks.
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

// requireCoverage fails unless the service has indexed every height from lowest
// to highest. A search without an upper bound ends at the last height that
// the service indexed, and its result does not show that the chain is ahead.
// A service that lacks only the newest heights has until the deadline.
func (s *SearchService) requireCoverage(ctx context.Context, lowest, highest int64, deadline time.Time) error {
	for {
		var indexed struct {
			Coverage []eventsearch.HeightRange `json:"coverage"`
		}
		if err := s.call(ctx, "coverage", nil, &indexed); err != nil {
			return err
		}
		behind := false
		for _, r := range indexed.Coverage {
			if r.MinHeight <= lowest && r.MaxHeight >= highest {
				return nil
			}
			behind = behind || r.MinHeight <= lowest
		}
		if !behind || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-time.After(searchCatchUpPoll):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return fmt.Errorf("the search service has not indexed all heights from %d to %d", lowest, highest)
}

// search asks the search service first, if there is one, and otherwise runs
// local. The service must have indexed the chain up to maxHeight, or up to the
// last committed block if maxHeight is zero. The finish step completes a result of the service, and its error also
// leads to local.
func search[T any](
	ctx context.Context,
	env *Environment,
	method string,
	params map[string]any,
	maxHeight int64,
	finish func(*T) error,
	local func() (*T, error),
) (*T, error) {
	service := env.SearchService
	if service == nil {
		return local()
	}
	result, serviceErr := askService(ctx, env, method, params, maxHeight, finish)
	if serviceErr == nil {
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A wrong query also ends here, so that the node words its error.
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

func askService[T any](ctx context.Context, env *Environment, method string, params map[string]any, maxHeight int64, finish func(*T) error) (*T, error) {
	ctx, cancel := context.WithTimeout(ctx, searchServiceTimeout)
	defer cancel()
	state, err := env.StateStore.Load()
	if err != nil {
		return nil, err
	}
	highest := state.LastBlockHeight
	var deadline time.Time
	if maxHeight > 0 && maxHeight < highest {
		highest = maxHeight
	} else {
		deadline = env.SearchService.catchUpDeadline(highest)
	}
	if err := env.SearchService.requireCoverage(ctx, env.BlockStore.Base(), highest, deadline); err != nil {
		return nil, err
	}
	result := new(T)
	if err := env.SearchService.call(ctx, method, params, result); err != nil {
		return nil, err
	}
	return result, finish(result)
}

// queryMaxHeight returns the upper bound that a query sets on the height key, or
// zero without one. A query that does not parse has none, and fails later.
func queryMaxHeight(text, heightKey string) int64 {
	if len(text) > maxQueryLength {
		return 0
	}
	q, err := cmtquery.New(text)
	if err != nil {
		return 0
	}
	conditions, err := q.ConditionsWithExactDecimals()
	if err != nil {
		return 0
	}
	_, heights, err := indexer.ExtractHeightFilter(conditions, heightKey)
	if err != nil {
		return 0
	}
	upper, ok := heights.UpperBound.(*big.Int)
	if !ok || !upper.IsInt64() {
		return 0
	}
	return max(0, upper.Int64())
}

// orEmpty undoes the JSON decoder's change of an empty list to nil, which the
// node would write as null.
func orEmpty[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
