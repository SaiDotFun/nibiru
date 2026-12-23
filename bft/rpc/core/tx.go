package core

import (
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
func (env *Environment) Tx(_ *rpctypes.Context, hash []byte, prove bool) (*ctypes.ResultTx, error) {
	// if index is disabled, return error
	if _, ok := env.TxIndexer.(*null.TxIndex); ok {
		return nil, fmt.Errorf("transaction indexing is disabled")
	}

	r, err := env.TxIndexer.Get(hash)
	if err != nil {
		return nil, err
	}

	if r == nil {
		return nil, fmt.Errorf("tx (%X) not found", hash)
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
	// if index is disabled, return error
	if _, ok := env.TxIndexer.(*null.TxIndex); ok {
		return nil, errors.New("transaction indexing is disabled")
	}

	if (query == nil) == (filter == nil) {
		return nil, errors.New("provide exactly one of query or filter")
	}
	page := kv.Page{Number: 1, Size: env.validatePerPage(perPagePtr), Descending: orderBy == "desc"}
	if pagePtr != nil {
		page.Number = *pagePtr
	}
	results, totalCount, err := env.matchingTransactions(ctx.Context(), query, filter, page)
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
		var proof types.TxProof
		if prove {
			block := env.BlockStore.LoadBlock(r.Height)
			if block != nil {
				proof = block.Txs.Proof(int(r.Index))
			}
		}

		apiResults = append(apiResults, &ctypes.ResultTx{
			Hash:     types.Tx(r.Tx).Hash(),
			Height:   r.Height,
			Index:    r.Index,
			TxResult: r.Result,
			Tx:       r.Tx,
			Proof:    proof,
		})
	}

	return &ctypes.ResultTxSearch{Txs: apiResults, TotalCount: totalCount}, nil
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
