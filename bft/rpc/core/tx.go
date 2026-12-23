package core

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex/null"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// Tx allows you to query the transaction results. `nil` could mean the
// transaction is in the mempool, invalidated, or was not sent in the first
// place.
// More: https://docs.cometbft.com/v0.38.x/rpc/#/Info/tx
func (env *Environment) Tx(ctx *rpctypes.Context, hash []byte, prove bool) (*ctypes.ResultTx, error) {
	// if index is disabled, ask the search service or return an error
	if env.lacksIndex("tx") {
		if env.SearchService == nil {
			return nil, fmt.Errorf("transaction %w", errSearchDisabled)
		}
		return env.serviceTx(ctx.Context(), hash, prove)
	}

	r, err := env.TxIndexer.Get(hash)
	if err != nil {
		return nil, err
	}

	if r == nil {
		return nil, notFound(hash)
	}

	var proof types.TxProof
	if prove {
		block := env.BlockStore.LoadBlock(r.Height)
		if block != nil {
			proof = block.Txs.Proof(int(r.Index))
		}
	}

	return &ctypes.ResultTx{
		Hash:     hash,
		Height:   r.Height,
		Index:    r.Index,
		TxResult: r.Result,
		Tx:       r.Tx,
		Proof:    proof,
	}, nil
}

// serviceTx looks a transaction up in the search service. The node checks the
// result and builds the proof.
func (env *Environment) serviceTx(ctx context.Context, hash []byte, prove bool) (*ctypes.ResultTx, error) {
	state, err := env.StateStore.Load()
	if err != nil {
		return nil, err
	}
	var indexed int64
	params := func(height int64) map[string]any {
		indexed = height
		return map[string]any{"hash": hash, "prove": false}
	}
	result, err := askService(ctx, env, "tx", heightRange{}, params, func(r *ctypes.ResultTx) error {
		if !bytes.Equal(types.Tx(r.Tx).Hash(), hash) {
			return fmt.Errorf("the search service returned another transaction for %X", hash)
		}
		if r.Height > env.BlockStore.Height() {
			return fmt.Errorf("the search service has the transaction at height %d, above the node", r.Height)
		}
		if !prove {
			return nil
		}
		return env.addProofs(&ctypes.ResultTxSearch{Txs: []*ctypes.ResultTx{r}}, true)
	})
	// The transaction can be in a block that the service does not have yet.
	if err != nil && err.Error() == notFound(hash).Error() && indexed < state.LastBlockHeight {
		return nil, fmt.Errorf("tx (%X) is unknown, and heights %d to %d are not indexed yet", hash, indexed+1, state.LastBlockHeight)
	}
	return result, err
}

func notFound(hash []byte) error { return fmt.Errorf("tx (%X) not found", hash) }

// TxSearch allows you to query for multiple transactions results. It returns a
// list of transactions (maximum ?per_page entries) and the total count.
// More: https://docs.cometbft.com/v0.38.x/rpc/#/Info/tx_search
func (env *Environment) TxSearch(
	ctx *rpctypes.Context,
	query string,
	prove bool,
	pagePtr, perPagePtr *int,
	orderBy string,
) (*ctypes.ResultTxSearch, error) {
	return env.txSearchRPC(ctx, &query, prove, pagePtr, perPagePtr, orderBy, nil)
}

func (env *Environment) txSearchRPC(
	ctx *rpctypes.Context,
	query *string,
	prove bool,
	pagePtr, perPagePtr *int,
	orderBy string,
	filter *kv.SearchFilter,
) (*ctypes.ResultTxSearch, error) {
	if (query == nil) == (filter == nil) {
		return nil, errors.New("provide exactly one of query or filter")
	}
	// The node builds the proofs, so it never asks the service for them.
	var heights heightRange
	if filter != nil {
		heights = heightRange{filter.MinHeight, filter.MaxHeight}
		// Limiting an invalid filter to the node's height could make it valid.
		if err := filter.Validate(); err != nil && env.SearchService != nil {
			return nil, err
		}
	} else if env.SearchService != nil {
		var err error
		if heights, err = queryHeights(*query, types.TxHeightKey); err != nil {
			return nil, err
		}
	}
	params := func(height int64) map[string]any {
		args := map[string]any{"page": pagePtr, "per_page": perPagePtr, "order_by": orderBy}
		if filter == nil {
			args["query"] = limitQuery(*query, types.TxHeightKey, heights, height)
			return args
		}
		limited := *filter
		if limited.MaxHeight == 0 || limited.MaxHeight > height {
			limited.MaxHeight = height
		}
		args["filter"] = limited
		return args
	}
	finish := func(result *ctypes.ResultTxSearch) error {
		result.Txs = orEmpty(result.Txs)
		if !prove {
			return nil
		}
		return env.addProofs(result, true)
	}
	return search(ctx.Context(), env, "tx_search", heights, params, finish, func() (*ctypes.ResultTxSearch, error) {
		result, err := env.localTxSearch(ctx.Context(), query, pagePtr, perPagePtr, orderBy, filter)
		if err != nil || !prove {
			return result, err
		}
		return result, env.addProofs(result, false)
	})
}

func (env *Environment) localTxSearch(
	ctx context.Context,
	query *string,
	pagePtr, perPagePtr *int,
	orderBy string,
	filter *kv.SearchFilter,
) (*ctypes.ResultTxSearch, error) {
	// if index is disabled, return error
	if _, ok := env.TxIndexer.(*null.TxIndex); ok {
		return nil, fmt.Errorf("transaction %w", errSearchDisabled)
	}
	page := kv.Page{Number: 1, Size: env.validatePerPage(perPagePtr), Descending: orderBy == "desc"}
	if pagePtr != nil {
		page.Number = *pagePtr
	}
	results, totalCount, err := env.matchingTransactions(ctx, query, filter, page)
	if err != nil {
		return nil, err
	}
	switch orderBy {
	case "desc", "asc", "":
	default:
		return nil, errors.New("expected order_by to be either `asc` or `desc` or empty")
	}
	if _, err := validatePage(pagePtr, page.Size, totalCount); err != nil {
		return nil, err
	}

	apiResults := make([]*ctypes.ResultTx, 0, len(results))
	for _, r := range results {
		apiResults = append(apiResults, &ctypes.ResultTx{
			Hash:     types.Tx(r.Tx).Hash(),
			Height:   r.Height,
			Index:    r.Index,
			TxResult: r.Result,
			Tx:       r.Tx,
		})
	}
	return &ctypes.ResultTxSearch{Txs: apiResults, TotalCount: totalCount}, nil
}

// addProofs proves each transaction against the node's own block. A transaction
// of a pruned block keeps an empty proof. With check, a transaction that the
// block does not hold at its index is an error.
func (env *Environment) addProofs(result *ctypes.ResultTxSearch, check bool) error {
	for _, r := range result.Txs {
		block := env.BlockStore.LoadBlock(r.Height)
		if block == nil {
			continue
		}
		if check && (int(r.Index) >= len(block.Txs) || !bytes.Equal(block.Txs[r.Index], r.Tx)) {
			return fmt.Errorf("transaction %X is not at index %d of block %d", r.Hash, r.Index, r.Height)
		}
		r.Proof = block.Txs.Proof(int(r.Index))
	}
	return nil
}

func (env *Environment) matchingTransactions(ctx context.Context, query *string, filter *kv.SearchFilter, page kv.Page) ([]*abci.TxResult, int, error) {
	if filter != nil {
		encoded, err := json.Marshal(filter)
		if err != nil {
			return nil, 0, err
		}
		if len(encoded) > 16*1024 {
			return nil, 0, errors.New("maximum structured transaction filter length exceeded")
		}
		index, ok := env.TxIndexer.(interface {
			SearchFilter(context.Context, kv.SearchFilter, kv.Page) ([]*abci.TxResult, int, error)
		})
		if !ok {
			return nil, 0, errors.New("structured transaction search is not supported by the configured transaction indexer")
		}
		searchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return index.SearchFilter(searchCtx, *filter, page)
	}

	if len(*query) > maxQueryLength {
		return nil, 0, errors.New("maximum query length exceeded")
	}
	q, err := cmtquery.New(*query)
	if err != nil {
		return nil, 0, err
	}
	index, ok := env.TxIndexer.(interface {
		SearchPage(context.Context, *cmtquery.Query, kv.Page) ([]*abci.TxResult, int, error)
	})
	if !ok {
		results, err := env.TxIndexer.Search(ctx, q)
		if err != nil {
			return nil, 0, err
		}
		return pageOfResults(results, page), len(results), nil
	}
	return index.SearchPage(ctx, q, page)
}

// pageOfResults sorts results in block order and returns one page of them. It
// returns nothing for a page out of range, which the caller rejects.
func pageOfResults(results []*abci.TxResult, page kv.Page) []*abci.TxResult {
	number, err := validatePage(&page.Number, page.Size, len(results))
	if err != nil {
		return nil
	}
	slices.SortFunc(results, func(a, b *abci.TxResult) int {
		order := cmp.Or(cmp.Compare(a.Height, b.Height), cmp.Compare(a.Index, b.Index))
		if page.Descending {
			return -order
		}
		return order
	})
	start := validateSkipCount(number, page.Size)
	return results[start:min(start+page.Size, len(results))]
}
