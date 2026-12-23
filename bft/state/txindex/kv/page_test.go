package kv

import (
	"fmt"
	"testing"

	db "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// readCounter counts how often each key is read.
type readCounter struct {
	db.DB
	reads map[string]int
}

func (c *readCounter) Get(key []byte) ([]byte, error) {
	c.reads[string(key)]++
	return c.DB.Get(key)
}

// A search reads each match once to check its position, and reads it again to
// decode the receipt. Only receipts on the page may be read twice.
func TestSearchLoadsOnlyPageReceipts(t *testing.T) {
	const matches, pageSize = 200, 10
	store := &readCounter{DB: db.NewMemDB()}
	idx := NewTxIndex(store)
	for height := int64(1); height <= matches; height++ {
		require.NoError(t, idx.Index(&abci.TxResult{
			Height: height,
			Tx:     types.Tx(fmt.Sprintf("tx-%d", height)),
			Result: abci.ExecTxResult{Events: []abci.Event{{
				Type: "message", Attributes: []abci.EventAttribute{{Key: "action", Value: "send", Index: true}},
			}}},
		}))
	}
	for name, search := range map[string]func(Page) ([]*abci.TxResult, int, error){
		"equality": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchPage(t.Context(), query.MustParse("message.action = 'send'"), page)
		},
		"exists": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchPage(t.Context(), query.MustParse("message.action EXISTS"), page)
		},
		"height": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchPage(t.Context(), query.MustParse("tx.height > 0"), page)
		},
		"structured height": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchFilter(t.Context(), SearchFilter{MinHeight: 1, MaxHeight: matches}, page)
		},
	} {
		t.Run(name, func(t *testing.T) {
			store.reads = map[string]int{}
			results, total, err := search(Page{Number: 2, Size: pageSize, Descending: true})
			require.NoError(t, err)
			require.Equal(t, matches, total)
			require.Len(t, results, pageSize)

			loaded := 0
			for _, reads := range store.reads {
				if reads > 1 {
					loaded++
				}
			}
			require.Equal(t, pageSize, loaded)
			for i, result := range results {
				require.EqualValues(t, matches-pageSize-i, result.Height)
				require.Equal(t, 2, store.reads[string(types.Tx(result.Tx).Hash())])
			}
		})
	}
}

func TestPageCollectorBoundsPositions(t *testing.T) {
	collector := newPageCollector(Page{Number: 3, Size: 10})
	for height := int64(100_000); height > 0; height-- {
		collector.add(eventMatch{height: height})
		require.Less(t, len(collector.matches), 60)
	}
	require.Equal(t, 100_000, collector.total)
	collector.trim()
	require.Len(t, collector.matches, 30)
	require.EqualValues(t, 30, collector.matches[29].height)
}

// Replacing a block can leave two transactions indexed at the same position.
func TestSearchKeepsHashesAtOnePositionApart(t *testing.T) {
	idx := NewTxIndex(db.NewMemDB())
	for i, attrs := range [][]abci.EventAttribute{
		{{Key: "a", Value: "1", Index: true}, {Key: "b", Value: "1", Index: true}},
		{{Key: "a", Value: "1", Index: true}},
		{{Key: "b", Value: "1", Index: true}},
	} {
		require.NoError(t, idx.Index(&abci.TxResult{
			Height: 5, Tx: types.Tx(fmt.Sprintf("tx-%d", i)),
			Result: abci.ExecTxResult{Events: []abci.Event{{Type: "e", Attributes: attrs}}},
		}))
	}
	for predicate, want := range map[string]int{"e.a = 1 AND e.b = 1": 1, "e.a = 1": 2, "tx.height = 5": 1} {
		_, total, err := idx.SearchPage(t.Context(), query.MustParse(predicate), Page{Number: 1, Size: 1})
		require.NoError(t, err)
		require.Equal(t, want, total, predicate)
	}
}

// Two transactions at one position each appear on one page, in both orders. They
// share a key in the height index, so the search uses an event.
func TestSearchPagesAtOnePosition(t *testing.T) {
	idx := NewTxIndex(db.NewMemDB())
	for _, tx := range []string{"first", "second"} {
		require.NoError(t, idx.Index(&abci.TxResult{Height: 5, Tx: types.Tx(tx), Result: abci.ExecTxResult{Events: []abci.Event{{
			Type: "message", Attributes: []abci.EventAttribute{{Key: "action", Value: "send", Index: true}},
		}}}}))
	}
	var orders [2][]string
	for i, descending := range []bool{false, true} {
		for number := 1; number <= 2; number++ {
			results, total, err := idx.SearchPage(t.Context(), query.MustParse("message.action = 'send'"),
				Page{Number: number, Size: 1, Descending: descending})
			require.NoError(t, err)
			require.Equal(t, 2, total)
			require.Len(t, results, 1)
			orders[i] = append(orders[i], string(results[0].Tx))
		}
	}
	require.ElementsMatch(t, []string{"first", "second"}, orders[0])
	require.Equal(t, []string{orders[0][1], orders[0][0]}, orders[1])
}

// A record that cannot be decoded fails only the page that it is on.
func TestSearchWithUnreadableReceipt(t *testing.T) {
	store := db.NewMemDB()
	idx := NewTxIndex(store)
	for height := int64(1); height <= 3; height++ {
		require.NoError(t, idx.Index(&abci.TxResult{Height: height, Tx: types.Tx(fmt.Sprintf("tx-%d", height))}))
	}
	// Height 2 keeps its position, and its result field holds no valid message.
	record := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 2)
	record = protowire.AppendBytes(protowire.AppendTag(record, 4, protowire.BytesType), []byte{0xff})
	require.NoError(t, store.Set(types.Tx("tx-2").Hash(), record))

	search := func(number int) ([]*abci.TxResult, int, error) {
		return idx.SearchPage(t.Context(), query.MustParse("tx.height > 0"), Page{Number: number, Size: 1})
	}
	for _, number := range []int{1, 3} {
		results, total, err := search(number)
		require.NoError(t, err)
		require.Equal(t, 3, total)
		require.Len(t, results, 1)
		require.EqualValues(t, number, results[0].Height)
	}
	_, _, err := search(2)
	require.ErrorContains(t, err, "failed to get Tx")
}
