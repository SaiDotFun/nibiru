package kv

import (
	"context"
	"testing"

	db "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
)

// TestSearchSlashInAttributeKey indexes two transactions whose attributes
// share the index text memo.label/desk/9, with the slash in the value of one
// and in the attribute key of the other, and requires each query to return
// only the transaction that has the attribute it names.
func TestSearchSlashInAttributeKey(t *testing.T) {
	idx := NewTxIndex(db.NewMemDB())
	newTx := func(name, key, value string, index uint32) *abci.TxResult {
		tx := txResultWithEvents([]abci.Event{{
			Type: "memo", Attributes: []abci.EventAttribute{
				{Key: key, Value: value, Index: true},
				{Key: "kind", Value: "note", Index: true},
			},
		}})
		tx.Tx = []byte(name)
		tx.Index = index
		require.NoError(t, idx.Index(tx))
		return tx
	}
	inValue := newTx("slash in value", "label", "desk/9", 0)
	inKey := newTx("slash in key", "label/desk", "9", 1)

	for _, test := range []struct {
		query string
		want  *abci.TxResult
	}{
		{"memo.label = 'desk/9'", inValue},
		{"memo.label/desk = '9'", inKey},
		{"memo.label/desk = 9", inKey},
		{"memo.label EXISTS", inValue},
		{"memo.label/desk EXISTS", inKey},
		{"memo.label CONTAINS 'desk'", inValue},
		{"memo.label/desk CONTAINS '9'", inKey},
		{"memo.label/desk > 8", inKey},
		{"memo.label/desk > 9", nil},
		{"memo.kind = 'note' AND memo.label EXISTS", inValue},
		{"memo.kind = 'note' AND memo.label/desk = 9 AND tx.height > 0", inKey},
	} {
		t.Run(test.query, func(t *testing.T) {
			for name, search := range map[string]func(context.Context, *query.Query) ([]*abci.TxResult, error){
				"event": idx.Search, "transaction": idx.SearchByTransaction,
			} {
				results, err := search(t.Context(), query.MustParse(test.query))
				require.NoError(t, err)
				if test.want == nil {
					require.Empty(t, results, name)
				} else {
					require.Equal(t, []*abci.TxResult{test.want}, results, name)
				}
			}
		})
	}
}

// TestSearchSlashInAttributeKeySameTransaction puts both attributes in
// different events of one transaction. A query that needs one event to have
// both the attribute and another value must not borrow the other event's key.
func TestSearchSlashInAttributeKeySameTransaction(t *testing.T) {
	idx := NewTxIndex(db.NewMemDB())
	tx := txResultWithEvents([]abci.Event{
		{Type: "memo", Attributes: []abci.EventAttribute{
			{Key: "label", Value: "desk/9", Index: true},
			{Key: "kind", Value: "value", Index: true},
		}},
		{Type: "memo", Attributes: []abci.EventAttribute{
			{Key: "label/desk", Value: "9", Index: true},
			{Key: "kind", Value: "key", Index: true},
		}},
	})
	require.NoError(t, idx.Index(tx))

	for text, matches := range map[string]bool{
		"memo.label = 'desk/9' AND memo.kind = 'value'": true,
		"memo.label = 'desk/9' AND memo.kind = 'key'":   false,
		"memo.label/desk = 9 AND memo.kind = 'key'":     true,
		"memo.label/desk = 9 AND memo.kind = 'value'":   false,
	} {
		results, err := idx.Search(t.Context(), query.MustParse(text))
		require.NoError(t, err)
		require.Equal(t, matches, len(results) == 1, text)
	}
}
