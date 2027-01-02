package kv

import (
	"cmp"
	"context"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	db "github.com/cometbft/cometbft-db"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/state/indexer"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
	"github.com/NibiruChain/nibiru/v2/bft/types"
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
				"event": idx.Search, "transaction": searchAll(idx),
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

	// In transaction scope, conditions may match different events of the same
	// transaction while still respecting exact attribute key boundaries.
	for text, matches := range map[string]bool{
		"memo.label = 'desk/9' AND memo.kind = 'key'":   true,
		"memo.label/desk = 9 AND memo.kind = 'value'":   true,
		"memo.label/desk = 'desk/9'":                    false,
		"memo.label = '9'":                              false,
		"memo.label = 'desk/9' AND memo.label/desk = 9": true,
	} {
		results, total, err := idx.SearchPage(t.Context(), query.MustParse(text), Page{Number: 1, Size: 10})
		require.NoError(t, err)
		if matches {
			require.Equal(t, 1, total, text)
			require.Len(t, results, 1, text)
		} else {
			require.Equal(t, 0, total, text)
			require.Empty(t, results, text)
		}
	}
}

func TestSearchCosmosDenomsAndTypeURLs(t *testing.T) {
	const (
		msgSend    = "/cosmos.bank.v1beta1.MsgSend"
		msgExecute = "/cosmwasm.wasm.v1.MsgExecuteContract"
		ibcDenom   = "1000ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2"
		tfDenom    = "500tf/nibi1contractaddr/uusd"
		factDenom  = "250factory/nibi1creator/mytoken"
	)

	idx := NewTxIndex(db.NewMemDB())
	realSend := &abci.TxResult{
		Height: 10,
		Index:  0,
		Tx:     types.Tx("real-send"),
		Result: abci.ExecTxResult{Events: []abci.Event{
			{Type: "message", Attributes: []abci.EventAttribute{
				{Key: "action", Value: msgSend, Index: true},
				{Key: "action", Value: msgSend, Index: true}, // duplicate attribute
			}},
			{Type: "transfer", Attributes: []abci.EventAttribute{
				{Key: "amount", Value: ibcDenom, Index: true},
			}},
			{Type: "transfer", Attributes: []abci.EventAttribute{
				{Key: "amount", Value: ibcDenom, Index: true}, // duplicate event
			}},
		}},
	}
	realWasm := &abci.TxResult{
		Height: 10,
		Index:  1,
		Tx:     types.Tx("real-wasm"),
		Result: abci.ExecTxResult{Events: []abci.Event{
			{Type: "message", Attributes: []abci.EventAttribute{
				{Key: "action", Value: msgExecute, Index: true},
			}},
			{Type: "transfer", Attributes: []abci.EventAttribute{
				{Key: "amount", Value: tfDenom, Index: true},
				{Key: "amount", Value: factDenom, Index: true},
			}},
		}},
	}
	// Decoy shares the exact slash-joined index text of realSend/realWasm, but
	// places the slash inside the attribute key instead of the value.
	decoy := &abci.TxResult{
		Height: 10,
		Index:  2,
		Tx:     types.Tx("decoy-slash-key"),
		Result: abci.ExecTxResult{Events: []abci.Event{
			{Type: "message", Attributes: []abci.EventAttribute{
				{Key: "action/cosmos.bank.v1beta1.MsgSend", Value: "", Index: true},
			}},
			{Type: "transfer", Attributes: []abci.EventAttribute{
				{Key: "amount/1000ibc", Value: "27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2", Index: true},
				{Key: "amount/500tf", Value: "nibi1contractaddr/uusd", Index: true},
			}},
		}},
	}
	// Repeated tx: height 10 has MsgSend + ibcDenom, overwritten at height 11
	// with MsgExecuteContract + tfDenom.
	repeatedOld := &abci.TxResult{
		Height: 10,
		Index:  3,
		Tx:     types.Tx("repeated-tx"),
		Result: abci.ExecTxResult{Events: []abci.Event{
			{Type: "message", Attributes: []abci.EventAttribute{{Key: "action", Value: msgSend, Index: true}}},
			{Type: "transfer", Attributes: []abci.EventAttribute{{Key: "amount", Value: ibcDenom, Index: true}}},
		}},
	}
	repeatedNew := &abci.TxResult{
		Height: 11,
		Index:  0,
		Tx:     types.Tx("repeated-tx"),
		Result: abci.ExecTxResult{Events: []abci.Event{
			{Type: "message", Attributes: []abci.EventAttribute{{Key: "action", Value: msgExecute, Index: true}}},
			{Type: "transfer", Attributes: []abci.EventAttribute{{Key: "amount", Value: tfDenom, Index: true}}},
		}},
	}

	for _, tx := range []*abci.TxResult{realSend, realWasm, decoy, repeatedOld, repeatedNew} {
		require.NoError(t, idx.Index(tx))
	}

	for _, tc := range []struct {
		query string
		want  []*abci.TxResult
	}{
		{fmt.Sprintf("message.action = '%s'", msgSend), []*abci.TxResult{realSend}},
		{fmt.Sprintf("message.action = '%s'", msgExecute), []*abci.TxResult{realWasm, repeatedNew}},
		{fmt.Sprintf("transfer.amount = '%s'", ibcDenom), []*abci.TxResult{realSend}},
		{fmt.Sprintf("transfer.amount = '%s'", tfDenom), []*abci.TxResult{realWasm, repeatedNew}},
		{fmt.Sprintf("transfer.amount = '%s'", factDenom), []*abci.TxResult{realWasm}},
		{"transfer.amount CONTAINS 'ibc/'", []*abci.TxResult{realSend}},
		{"transfer.amount CONTAINS 'tf/'", []*abci.TxResult{realWasm, repeatedNew}},
		{"transfer.amount CONTAINS 'factory/'", []*abci.TxResult{realWasm}},
		{"transfer.amount/500tf = 'nibi1contractaddr/uusd'", []*abci.TxResult{decoy}},
		{"transfer.amount/1000ibc EXISTS", []*abci.TxResult{decoy}},
		{fmt.Sprintf("message.action = '%s' AND transfer.amount = '%s'", msgSend, ibcDenom), []*abci.TxResult{realSend}},
		{fmt.Sprintf("message.action = '%s' AND transfer.amount = '%s'", msgExecute, tfDenom), []*abci.TxResult{realWasm, repeatedNew}},
		{fmt.Sprintf("message.action = '%s' AND transfer.amount = '%s'", msgSend, tfDenom), nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got, total, err := idx.SearchPage(t.Context(), query.MustParse(tc.query), Page{Number: 1, Size: 10})
			require.NoError(t, err)
			require.Equal(t, len(tc.want), total)
			if len(tc.want) == 0 {
				require.Empty(t, got)
			} else {
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func TestRawTxResultMatchesZeroAllocs(t *testing.T) {
	tx := &abci.TxResult{
		Height: 42,
		Index:  3,
		Tx:     bytesOfSize(2048),
		Result: abci.ExecTxResult{
			Log: "some log payload",
			Events: []abci.Event{
				{Type: "coin_spent", Attributes: []abci.EventAttribute{
					{Key: "spender", Value: "nibi1abc", Index: true},
					{Key: "amount", Value: "100unibi", Index: true},
				}},
				{Type: "message", Attributes: []abci.EventAttribute{
					{Key: "action", Value: "/cosmos.bank.v1beta1.MsgSend", Index: true},
					{Key: "unindexed", Value: "secret", Index: false},
				}},
				{Type: "transfer", Attributes: []abci.EventAttribute{
					{Key: "amount", Value: "500tf/nibi1contract/uusd", Index: true},
				}},
			},
		},
	}
	raw, err := proto.Marshal(tx)
	require.NoError(t, err)

	for _, tc := range []struct {
		name          string
		query         string
		byTransaction bool
		want          bool
	}{
		{"cosmos type url", "message.action = '/cosmos.bank.v1beta1.MsgSend'", true, true},
		{"tf denom contains", "transfer.amount CONTAINS 'tf/'", true, true},
		{"multi event tx scope", "message.action = '/cosmos.bank.v1beta1.MsgSend' AND transfer.amount = '500tf/nibi1contract/uusd'", true, true},
		{"multi event event scope mismatch", "message.action = '/cosmos.bank.v1beta1.MsgSend' AND transfer.amount = '500tf/nibi1contract/uusd'", false, false},
		{"exists", "message.action EXISTS", true, true},
		{"unindexed attr rejected", "message.unindexed = 'secret'", true, false},
		{"slash key mismatch", "message.action/cosmos.bank.v1beta1.MsgSend = ''", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conds, err := query.MustParse(tc.query).ConditionsWithExactDecimals()
			require.NoError(t, err)
			ranges, rangeIndexes, err := indexer.CollectHistoricalRanges(conds)
			require.NoError(t, err)
			preds := buildAttrPredicates(conds, ranges, rangeIndexes)

			got, err := rawTxResultMatches(raw, tx.Height, tx.Index, preds, tc.byTransaction)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)

			allocs := testing.AllocsPerRun(200, func() {
				matched, matchErr := rawTxResultMatches(raw, tx.Height, tx.Index, preds, tc.byTransaction)
				if matchErr != nil || matched != tc.want {
					t.Fatalf("unexpected result matched=%v err=%v", matched, matchErr)
				}
			})
			require.Zero(t, allocs, "expected zero heap allocations for %s", tc.name)
		})
	}
}

func bytesOfSize(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

func TestRawTxResultMatchesProtobufEdgeCases(t *testing.T) {
	// 1. Out-of-order Event fields (attributes before type) + explicit index=false
	// overriding index=true + merged ExecTxResult (two field-4 messages).
	attrDisabled := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "label")
	attrDisabled = protowire.AppendString(protowire.AppendTag(attrDisabled, 2, protowire.BytesType), "hidden")
	attrDisabled = protowire.AppendVarint(protowire.AppendTag(attrDisabled, 3, protowire.VarintType), 1)
	attrDisabled = protowire.AppendVarint(protowire.AppendTag(attrDisabled, 3, protowire.VarintType), 0)

	attrEnabled := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "label/desk")
	attrEnabled = protowire.AppendString(protowire.AppendTag(attrEnabled, 2, protowire.BytesType), "9")
	attrEnabled = protowire.AppendVarint(protowire.AppendTag(attrEnabled, 3, protowire.VarintType), 1)

	event1 := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), attrDisabled)
	event1 = protowire.AppendString(protowire.AppendTag(event1, 1, protowire.BytesType), "ignored")
	event1 = protowire.AppendString(protowire.AppendTag(event1, 1, protowire.BytesType), "memo") // last wins

	event2 := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), attrEnabled)
	event2 = protowire.AppendString(protowire.AppendTag(event2, 1, protowire.BytesType), "memo")

	res1 := protowire.AppendBytes(protowire.AppendTag(nil, 7, protowire.BytesType), event1)
	res2 := protowire.AppendBytes(protowire.AppendTag(nil, 7, protowire.BytesType), event2)

	raw := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 7)
	raw = protowire.AppendVarint(protowire.AppendTag(raw, 2, protowire.VarintType), 2)
	raw = protowire.AppendBytes(protowire.AppendTag(raw, 4, protowire.BytesType), res1)
	raw = protowire.AppendBytes(protowire.AppendTag(raw, 4, protowire.BytesType), res2)

	// Confirm hidden attribute (index overridden to 0) does not match.
	pHidden := []attrPredicate{{compositeKey: "memo.label", op: query.OpEqual, operand: "hidden"}}
	matched, err := rawTxResultMatches(raw, 7, 2, pHidden, true)
	require.NoError(t, err)
	require.False(t, matched)

	// Confirm second merged ExecTxResult's out-of-order Event matches.
	pKey := []attrPredicate{{compositeKey: "memo.label/desk", op: query.OpEqual, operand: "9"}}
	matched, err = rawTxResultMatches(raw, 7, 2, pKey, true)
	require.NoError(t, err)
	require.True(t, matched)

	// 2. Overflow predicateTracker (>128 predicates).
	var manyAttrs []abci.EventAttribute
	var manyPreds []attrPredicate
	for i := range 140 {
		k := fmt.Sprintf("k%d", i)
		v := fmt.Sprintf("v/%d", i)
		manyAttrs = append(manyAttrs, abci.EventAttribute{Key: k, Value: v, Index: true})
		manyPreds = append(manyPreds, attrPredicate{compositeKey: "big." + k, op: query.OpEqual, operand: v})
	}
	bigRaw, err := proto.Marshal(&abci.TxResult{
		Height: 1,
		Index:  0,
		Result: abci.ExecTxResult{Events: []abci.Event{{Type: "big", Attributes: manyAttrs}}},
	})
	require.NoError(t, err)
	matched, err = rawTxResultMatches(bigRaw, 1, 0, manyPreds, false)
	require.NoError(t, err)
	require.True(t, matched)

	manyPreds[139].operand = "v/nope"
	matched, err = rawTxResultMatches(bigRaw, 1, 0, manyPreds, false)
	require.NoError(t, err)
	require.False(t, matched)
}

// TestSearchParityAgainstReferenceEvaluator verifies that both Search (event
// scope) and SearchPage (transaction scope, ascending and descending across
// all pages) match a direct full-decode reference evaluator on representative
// data containing repeated txs, multi-event txs, unindexed attributes, slashes
// in keys and values, Cosmos type URLs, IBC/token-factory denoms, and typed
// comparisons.
func TestSearchParityAgainstReferenceEvaluator(t *testing.T) {
	idx := NewTxIndex(db.NewMemDB())
	rng := rand.New(rand.NewSource(3135))

	actions := []string{
		"/cosmos.bank.v1beta1.MsgSend",
		"/cosmwasm.wasm.v1.MsgExecuteContract",
		"send",
		"send/all",
	}
	denoms := []string{
		"100ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2",
		"500tf/nibi1contract/uusd",
		"250factory/nibi1creator/mytoken",
		"100unibi",
	}

	lastByHash := map[string]*abci.TxResult{}
	for height := int64(1); height <= 110; height++ {
		batch := txindex.NewBatch(6)
		for i := range uint32(6) {
			tx := types.Tx(fmt.Sprintf("tx-%d-%d", height, i))
			if rng.Intn(6) == 0 {
				tx = types.Tx(fmt.Sprintf("rep-%d", rng.Intn(25)))
			}
			events := []abci.Event{
				{Type: "message", Attributes: []abci.EventAttribute{
					{Key: "action", Value: actions[rng.Intn(len(actions))], Index: true},
					{Key: "internal", Value: "hidden", Index: false},
				}},
			}
			// Add colliding slash-in-key vs slash-in-value events.
			if rng.Intn(3) == 0 {
				events = append(events, abci.Event{Type: "memo", Attributes: []abci.EventAttribute{
					{Key: "label", Value: fmt.Sprintf("desk/%d", rng.Intn(15)), Index: true},
					{Key: "kind", Value: "val", Index: true},
				}})
			}
			if rng.Intn(3) == 0 {
				events = append(events, abci.Event{Type: "memo", Attributes: []abci.EventAttribute{
					{Key: "label/desk", Value: fmt.Sprintf("%d", rng.Intn(15)), Index: true},
					{Key: "kind", Value: "key", Index: true},
				}})
			}
			for range 1 + rng.Intn(2) {
				events = append(events, abci.Event{Type: "transfer", Attributes: []abci.EventAttribute{
					{Key: "amount", Value: denoms[rng.Intn(len(denoms))], Index: true},
					{Key: "qty", Value: fmt.Sprintf("%d", rng.Intn(25)), Index: true},
					{Key: "price", Value: fmt.Sprintf("0.%02d", 1+rng.Intn(99)), Index: true},
				}})
			}
			res := &abci.TxResult{
				Height: height,
				Index:  i,
				Tx:     tx,
				Result: abci.ExecTxResult{Events: events},
			}
			require.NoError(t, batch.Add(res))
			lastByHash[string(tx.Hash())] = res
		}
		require.NoError(t, idx.AddBatch(batch))
	}

	all := make([]*abci.TxResult, 0, len(lastByHash))
	for _, r := range lastByHash {
		all = append(all, r)
	}
	slices.SortFunc(all, func(a, b *abci.TxResult) int {
		return cmp.Or(cmp.Compare(a.Height, b.Height), cmp.Compare(a.Index, b.Index))
	})

	referenceEval := func(q *query.Query, byTransaction bool) []*abci.TxResult {
		conds, err := q.ConditionsWithExactDecimals()
		require.NoError(t, err)
		hash, conds, conflicting, err := extractHashFilter(conds)
		require.NoError(t, err)
		conds, heightRange, err := indexer.ExtractHeightFilter(conds, types.TxHeightKey)
		require.NoError(t, err)
		ranges, rangeIndexes, err := indexer.CollectHistoricalRanges(conds)
		require.NoError(t, err)
		if conflicting {
			return nil
		}
		heightInfo := HeightInfo{heightRange: heightRange}
		preds := buildAttrPredicates(conds, ranges, rangeIndexes)

		var out []*abci.TxResult
		for _, tx := range all {
			if hash != nil && string(types.Tx(tx.Tx).Hash()) != string(hash) {
				continue
			}
			if !checkHeightConditions(heightInfo, tx.Height) {
				continue
			}
			if len(preds) > 0 && !receiptEventsMatch(tx.Result.Events, preds, byTransaction) {
				continue
			}
			out = append(out, tx)
		}
		return out
	}

	sampleHash := fmt.Sprintf("%X", types.Tx(all[len(all)/2].Tx).Hash())
	queries := []string{
		"message.action = '/cosmos.bank.v1beta1.MsgSend'",
		"message.action = '/cosmwasm.wasm.v1.MsgExecuteContract'",
		"message.action = 'send'",
		"message.action = 'send/all'",
		"message.action CONTAINS 'Msg'",
		"message.internal = 'hidden'",
		"transfer.amount = '100ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2'",
		"transfer.amount = '500tf/nibi1contract/uusd'",
		"transfer.amount CONTAINS 'ibc/'",
		"transfer.amount CONTAINS 'tf/'",
		"transfer.amount CONTAINS 'factory/'",
		"memo.label = 'desk/9'",
		"memo.label/desk = 9",
		"memo.label/desk = '9'",
		"memo.label EXISTS",
		"memo.label/desk EXISTS",
		"memo.label CONTAINS 'desk/'",
		"memo.label/desk > 8",
		"memo.label/desk >= 5 AND memo.label/desk <= 10",
		"memo.label = 'desk/9' AND memo.kind = 'val'",
		"memo.label = 'desk/9' AND memo.kind = 'key'",
		"memo.label/desk = 9 AND memo.kind = 'key'",
		"memo.label/desk = 9 AND memo.kind = 'val'",
		"message.action = '/cosmos.bank.v1beta1.MsgSend' AND transfer.amount CONTAINS 'tf/'",
		"message.action = '/cosmos.bank.v1beta1.MsgSend' AND transfer.qty >= 15 AND tx.height >= 10 AND tx.height < 100",
		"transfer.price > 0.50 AND transfer.price <= 0.80",
		"tx.height = 100",
		"tx.height >= 9 AND tx.height <= 102",
		fmt.Sprintf("tx.hash = '%s'", sampleHash),
		fmt.Sprintf("tx.hash = '%s' AND message.action EXISTS", sampleHash),
		"memo.label/desk = 9999", // empty result set
	}

	for _, qStr := range queries {
		t.Run(qStr, func(t *testing.T) {
			q := query.MustParse(qStr)

			// 1. Event-scoped Search parity.
			wantEvent := referenceEval(q, false)
			gotEvent, err := idx.Search(t.Context(), q)
			require.NoError(t, err)
			if len(wantEvent) == 0 {
				require.Empty(t, gotEvent)
			} else {
				require.Equal(t, wantEvent, gotEvent)
			}

			// 2. Transaction-scoped SearchPage parity across asc/desc and all pages.
			wantTx := referenceEval(q, true)
			for _, desc := range []bool{false, true} {
				ordered := slices.Clone(wantTx)
				if desc {
					slices.Reverse(ordered)
				}
				const pageSize = 13
				pages := max(1, (len(ordered)+pageSize-1)/pageSize)
				for p := 1; p <= pages; p++ {
					got, total, err := idx.SearchPage(t.Context(), q, Page{Number: p, Size: pageSize, Descending: desc})
					require.NoError(t, err)
					require.Equal(t, len(ordered), total)
					start := (p - 1) * pageSize
					end := min(start+pageSize, len(ordered))
					if start >= len(ordered) {
						require.Empty(t, got)
					} else {
						require.Equal(t, ordered[start:end], got)
					}
				}
				// Page past end returns empty slice with exact total.
				got, total, err := idx.SearchPage(t.Context(), q, Page{Number: pages + 1, Size: pageSize, Descending: desc})
				require.NoError(t, err)
				require.Equal(t, len(ordered), total)
				require.Empty(t, got)
			}
		})
	}
}
