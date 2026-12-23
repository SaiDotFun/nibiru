// Package parity compares the Rust query engine with the node's indexers. It
// runs only when PARITY_CASES names a file that the Rust side wrote:
//
//	go run ./search/bench dump -blocks 150 > blocks.jsonl
//	export PARITY_BLOCKS=$PWD/blocks.jsonl PARITY_CASES=$PWD/cases.json
//	(cd search && cargo test -p nibiru-search-query -- --ignored write_parity_cases)
//	go test ./search/crates/query/parity -v
package parity

import (
	"context"
	"encoding/json"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/state/indexer"
	blockkv "github.com/NibiruChain/nibiru/v2/bft/state/indexer/block/kv"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
	txkv "github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

type event struct {
	Kind       string
	Attributes []struct {
		Key, Value string
		Index      bool
	}
}

// position is a height and a transaction index, which is zero for a block.
type position [2]int64

type answer struct {
	Found []position
	Error string
	// NotCovered marks a query that names a height above the last indexed one.
	// The Rust engine refuses it on purpose.
	NotCovered bool `json:"not_covered"`
}

type input struct {
	Blocks []struct {
		Height int64
		Txs    []struct {
			Index uint32
			// A []byte field would expect base64 instead of numbers.
			Bytes  []uint16
			Code   uint32
			Events []event
		}
		BlockEvents []event `json:"block_events"`
	}
	Cases []struct {
		Query    string
		Filter   txkv.SearchFilter
		Tx       answer
		TxFilter answer `json:"tx_filter"`
		Block    answer
	}
}

// timeDetail is the part of a message that names Go's time layouts. The Rust
// engine quotes the value instead.
var timeDetail = regexp.MustCompile(`(invalid (DATE|TIME) value: ).*`)

func abciEvents(events []event) []abci.Event {
	out := make([]abci.Event, len(events))
	for i, e := range events {
		out[i].Type = e.Kind
		for _, a := range e.Attributes {
			out[i].Attributes = append(out[i].Attributes, abci.EventAttribute{Key: a.Key, Value: a.Value, Index: a.Index})
		}
	}
	return out
}

// rangeOnSlash reports a range on an attribute whose name contains a slash.
func rangeOnSlash(t *testing.T, q *query.Query) bool {
	conditions, err := q.ConditionsWithExactDecimals()
	require.NoError(t, err)
	ranges, _, err := indexer.CollectHistoricalRanges(conditions)
	require.NoError(t, err)
	for name := range ranges {
		if strings.Contains(name, "/") {
			return true
		}
	}
	return false
}

func namesHeightAbove(q *query.Query, key string, top int64) bool {
	conditions, err := q.ConditionsWithExactDecimals()
	if err != nil {
		return false
	}
	return slices.ContainsFunc(conditions, func(c query.Condition) bool {
		height, ok := c.Operand.(*big.Int)
		return c.CompositeKey == key && ok && height.Cmp(big.NewInt(top)) > 0
	})
}

func TestEngineMatchesNode(t *testing.T) {
	path := os.Getenv("PARITY_CASES")
	if path == "" {
		t.Skip("PARITY_CASES is not set")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var in input
	require.NoError(t, json.Unmarshal(raw, &in))
	require.NotEmpty(t, in.Cases)

	txs, blocks := txkv.NewTxIndex(dbm.NewMemDB()), blockkv.New(dbm.NewMemDB())
	for _, b := range in.Blocks {
		batch := txindex.NewBatch(int64(len(b.Txs)))
		for _, tx := range b.Txs {
			bz := make([]byte, len(tx.Bytes))
			for i, n := range tx.Bytes {
				bz[i] = byte(n)
			}
			require.NoError(t, batch.Add(&abci.TxResult{
				Height: b.Height, Index: tx.Index, Tx: bz,
				Result: abci.ExecTxResult{Code: tx.Code, Events: abciEvents(tx.Events)},
			}))
		}
		require.NoError(t, txs.AddBatch(batch))
		require.NoError(t, blocks.Index(types.EventDataNewBlockEvents{Height: b.Height, Events: abciEvents(b.BlockEvents)}))
	}

	ctx := context.Background()
	top := in.Blocks[len(in.Blocks)-1].Height
	compared, matched, slashes, refused := 0, 0, 0, 0
	// above says whether the search names a height above the last indexed one.
	check := func(label any, above bool, rust answer, results []*abci.TxResult, heights []int64, err error) {
		if rust.NotCovered && above && err == nil {
			refused++
			return
		}
		var node answer
		if err != nil {
			node.Error = timeDetail.ReplaceAllString(err.Error(), "$1")
			rust.Error = timeDetail.ReplaceAllString(rust.Error, "$1")
		}
		for _, r := range results {
			node.Found = append(node.Found, position{r.Height, int64(r.Index)})
		}
		for _, h := range heights {
			node.Found = append(node.Found, position{h, 0})
		}
		slices.SortFunc(node.Found, func(a, b position) int { return slices.Compare(a[:], b[:]) })
		compared++
		if len(node.Found) > 0 {
			matched++
		}
		if rust.NotCovered || node.Error != rust.Error || !slices.Equal(node.Found, rust.Found) {
			t.Errorf("%+v\nnode: %+v\nrust: %+v", label, node, rust)
		}
	}
	for _, c := range in.Cases {
		results, err := txs.SearchFilter(ctx, c.Filter)
		check(c.Filter, max(c.Filter.MinHeight, c.Filter.MaxHeight) > top, c.TxFilter, results, nil, err)
		q, err := query.New(c.Query)
		if err != nil {
			check(c.Query, false, c.Tx, nil, nil, err)
			check(c.Query, false, c.Block, nil, nil, err)
			continue
		}
		results, err = txs.SearchByTransaction(ctx, q)
		if err == nil && rangeOnSlash(t, q) {
			// The node's keys cannot separate a slash in the name from the
			// value, so it finds nothing here. The Rust index can.
			require.Empty(t, results)
			require.Empty(t, c.Tx.Error)
			require.True(t, !c.Tx.NotCovered || namesHeightAbove(q, types.TxHeightKey, top), c.Query)
			slashes++
		} else {
			check(c.Query, namesHeightAbove(q, types.TxHeightKey, top), c.Tx, results, nil, err)
		}
		heights, err := blocks.Search(ctx, q)
		check(c.Query, namesHeightAbove(q, types.BlockHeightKey, top), c.Block, nil, heights, err)
	}
	t.Logf("%d searches compared, %d of them with results", compared, matched)
	t.Logf("skipped: %d ranges on names with a slash, %d heights above the index", slashes, refused)
	require.Greater(t, matched, compared/10, "too few searches find anything")
}
