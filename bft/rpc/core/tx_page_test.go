package core

import (
	"cmp"
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"strings"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/tmhash"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex/kv"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func searchEvent(typ string, attrs ...string) abci.Event {
	event := abci.Event{Type: typ}
	for i := 0; i < len(attrs); i += 2 {
		event.Attributes = append(event.Attributes, abci.EventAttribute{Key: attrs[i], Value: attrs[i+1], Index: true})
	}
	return event
}

// hasAttr reports whether any event of the transaction has a matching value.
func hasAttr(tx *abci.TxResult, typ, key string, match func(string) bool) bool {
	return slices.ContainsFunc(tx.Result.Events, func(event abci.Event) bool {
		return event.Type == typ && slices.ContainsFunc(event.Attributes, func(attr abci.EventAttribute) bool {
			return attr.Key == key && match(attr.Value)
		})
	})
}

func equals(want string) func(string) bool {
	return func(value string) bool { return value == want }
}

// indexRandomTxs indexes blocks whose heights cross digit boundaries, with
// transactions included more than once. It returns the last inclusion of each
// transaction, which is the only one that a search may return.
func indexRandomTxs(t *testing.T, index *kv.TxIndex) []*abci.TxResult {
	t.Helper()
	rng := rand.New(rand.NewSource(8))
	last := map[string]*abci.TxResult{}
	for height := int64(1); height <= 115; height++ {
		batch := txindex.NewBatch(12)
		for i := range uint32(12) {
			tx := types.Tx(fmt.Sprintf("tx-%d-%d", height, i))
			if rng.Intn(5) == 0 {
				tx = types.Tx(fmt.Sprintf("repeated-%d", rng.Intn(40)))
			}
			events := []abci.Event{
				searchEvent("message", "action", []string{"send", "send/all", "swap"}[rng.Intn(3)]),
			}
			for range rng.Intn(4) {
				events = append(events, searchEvent("transfer",
					"sender", []string{"alice", "bob"}[rng.Intn(2)],
					"amount", fmt.Sprint(rng.Intn(20)),
				))
			}
			result := &abci.TxResult{Height: height, Index: i, Tx: tx, Result: abci.ExecTxResult{
				Code: uint32(rng.Intn(2)), Events: events,
			}}
			require.NoError(t, batch.Add(result))
			last[string(tx)] = result
		}
		require.NoError(t, index.AddBatch(batch))
	}
	results := make([]*abci.TxResult, 0, len(last))
	for _, result := range last {
		results = append(results, result)
	}
	slices.SortFunc(results, func(a, b *abci.TxResult) int {
		return cmp.Or(cmp.Compare(a.Height, b.Height), cmp.Compare(a.Index, b.Index))
	})
	return results
}

func TestTxSearchPages(t *testing.T) {
	index := kv.NewTxIndex(dbm.NewMemDB())
	all := indexRandomTxs(t, index)
	env := &Environment{TxIndexer: index}

	eq := func(value string) *string { return &value }
	send := func(tx *abci.TxResult) bool { return hasAttr(tx, "message", "action", equals("send")) }
	alice := func(tx *abci.TxResult) bool { return hasAttr(tx, "transfer", "sender", equals("alice")) }
	above := func(tx *abci.TxResult) bool {
		return hasAttr(tx, "transfer", "amount", func(value string) bool { return len(value) == 2 })
	}
	for _, test := range []struct {
		name   string
		query  string
		filter *kv.SearchFilter
		match  func(*abci.TxResult) bool
	}{
		{name: "equality", query: "message.action = 'send'", match: send},
		{name: "equality within heights", query: "message.action = 'send' AND tx.height >= 9 AND tx.height < 101", match: func(tx *abci.TxResult) bool {
			return send(tx) && tx.Height >= 9 && tx.Height < 101
		}},
		{name: "two equalities", query: "message.action = 'send' AND transfer.sender = 'alice'", match: func(tx *abci.TxResult) bool {
			return send(tx) && alice(tx)
		}},
		{name: "three equalities", query: "transfer.amount = 7 AND transfer.sender = 'alice' AND message.action = 'send'", match: func(tx *abci.TxResult) bool {
			return send(tx) && alice(tx) && hasAttr(tx, "transfer", "amount", equals("7"))
		}},
		{name: "equality at a height", query: "tx.height = 100 AND transfer.sender = 'alice'", match: func(tx *abci.TxResult) bool {
			return tx.Height == 100 && alice(tx)
		}},
		{name: "height range", query: "tx.height > 0", match: func(*abci.TxResult) bool { return true }},
		{name: "height", query: "tx.height = 10", match: func(tx *abci.TxResult) bool { return tx.Height == 10 }},
		{name: "exists", query: "transfer.sender EXISTS", match: func(tx *abci.TxResult) bool {
			return hasAttr(tx, "transfer", "sender", func(string) bool { return true })
		}},
		{name: "contains", query: "message.action CONTAINS 's' AND message.action CONTAINS 'end'", match: func(tx *abci.TxResult) bool {
			return hasAttr(tx, "message", "action", func(value string) bool { return strings.Contains(value, "end") })
		}},
		{name: "range", query: "transfer.amount >= 10", match: above},
		{name: "range and equality", query: "transfer.amount >= 10 AND message.action = 'send'", match: func(tx *abci.TxResult) bool {
			return above(tx) && send(tx)
		}},
		{name: "no match", query: "message.action = 'absent' AND transfer.sender = 'alice'", match: func(*abci.TxResult) bool { return false }},
		{name: "structured heights", filter: &kv.SearchFilter{MinHeight: 9, MaxHeight: 101}, match: func(tx *abci.TxResult) bool {
			return tx.Height >= 9 && tx.Height <= 101
		}},
		{name: "structured event", filter: &kv.SearchFilter{MinHeight: 9, Events: []kv.EventGroupFilter{{
			Type: "transfer", Attributes: []eventsearch.AttributeFilter{{Key: "sender", Eq: eq("alice")}, {Key: "amount", Eq: eq("7")}},
		}}}, match: func(tx *abci.TxResult) bool {
			return tx.Height >= 9 && slices.ContainsFunc(tx.Result.Events, func(event abci.Event) bool {
				return event.Type == "transfer" && event.Attributes[0].Value == "alice" && event.Attributes[1].Value == "7"
			})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			matches := []*abci.TxResult{}
			for _, tx := range all {
				if test.match(tx) {
					matches = append(matches, tx)
				}
			}
			var query *string
			if test.filter == nil {
				query = &test.query
			}
			for _, order := range []string{"", "asc", "desc"} {
				want := slices.Clone(matches)
				if order == "desc" {
					slices.Reverse(want)
				}
				perPage := 7
				pages := max(1, (len(want)+perPage-1)/perPage)
				for page := 1; page <= pages; page++ {
					got, err := env.txSearchRPC(&rpctypes.Context{}, query, false, &page, &perPage, order, test.filter)
					require.NoError(t, err)
					require.Equal(t, len(want), got.TotalCount)
					expected := []*coretypes.ResultTx{}
					for _, r := range want[(page-1)*perPage : min(page*perPage, len(want))] {
						expected = append(expected, &coretypes.ResultTx{
							Hash: types.Tx(r.Tx).Hash(), Height: r.Height, Index: r.Index, TxResult: r.Result, Tx: r.Tx,
						})
					}
					require.Equal(t, expected, got.Txs)
				}
				for _, page := range []int{-1, 0, pages + 1, int(^uint(0) >> 1)} {
					_, err := env.txSearchRPC(&rpctypes.Context{}, query, false, &page, &perPage, order, test.filter)
					require.EqualError(t, err, fmt.Sprintf("page should be within [1, %d] range, given %d", pages, page))
				}
				got, err := env.txSearchRPC(&rpctypes.Context{}, query, false, nil, nil, order, test.filter)
				require.NoError(t, err)
				require.Len(t, got.Txs, min(defaultPerPage, len(want)))
			}
			_, err := env.txSearchRPC(&rpctypes.Context{}, query, false, nil, nil, "random", test.filter)
			require.EqualError(t, err, "expected order_by to be either `asc` or `desc` or empty")
		})
	}
}

// A hash finds the last inclusion of a transaction, and only within the heights
// and events that the search asks for.
func TestTxSearchByHash(t *testing.T) {
	index := kv.NewTxIndex(dbm.NewMemDB())
	repeated := types.Tx("repeated")
	for _, tx := range []*abci.TxResult{
		{Height: 3, Tx: repeated, Result: abci.ExecTxResult{Events: []abci.Event{searchEvent("message", "action", "old")}}},
		{Height: 5, Tx: types.Tx("other"), Result: abci.ExecTxResult{Events: []abci.Event{searchEvent("message", "action", "new")}}},
		{Height: 7, Tx: repeated, Result: abci.ExecTxResult{Code: 1, Events: []abci.Event{searchEvent("message", "action", "new")}}},
	} {
		batch := txindex.NewBatch(1)
		require.NoError(t, batch.Add(tx))
		require.NoError(t, index.AddBatch(batch))
	}
	env := &Environment{TxIndexer: index}
	hash := fmt.Sprintf("%X", repeated.Hash())
	event := func(action string) []kv.EventGroupFilter {
		return []kv.EventGroupFilter{{Type: "message", Attributes: []eventsearch.AttributeFilter{{Key: "action", Eq: &action}}}}
	}
	for _, test := range []struct {
		name   string
		query  string
		filter kv.SearchFilter
		total  int
	}{
		{"hash", "", kv.SearchFilter{Hash: hash}, 1},
		{"last inclusion within the heights", " AND tx.height <= 7", kv.SearchFilter{Hash: hash, MaxHeight: 7}, 1},
		{"last inclusion above the heights", " AND tx.height <= 6", kv.SearchFilter{Hash: hash, MaxHeight: 6}, 0},
		{"event of the last inclusion", " AND message.action = 'new'", kv.SearchFilter{Hash: hash, Events: event("new")}, 1},
		{"event of an earlier inclusion", " AND message.action = 'old'", kv.SearchFilter{Hash: hash, Events: event("old")}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			query := fmt.Sprintf("tx.hash = '%s'%s", hash, test.query)
			for _, search := range []func(page int) (*coretypes.ResultTxSearch, error){
				func(page int) (*coretypes.ResultTxSearch, error) {
					return env.txSearchRPC(&rpctypes.Context{}, &query, false, &page, nil, "", nil)
				},
				func(page int) (*coretypes.ResultTxSearch, error) {
					return env.txSearchRPC(&rpctypes.Context{}, nil, false, &page, nil, "", &test.filter)
				},
			} {
				result, err := search(1)
				require.NoError(t, err)
				require.Equal(t, test.total, result.TotalCount)
				require.Len(t, result.Txs, test.total)
				if test.total == 1 {
					require.EqualValues(t, 7, result.Txs[0].Height)
					require.EqualValues(t, 1, result.Txs[0].TxResult.Code)
				}
				_, err = search(2)
				require.EqualError(t, err, "page should be within [1, 1] range, given 2")
			}
		})
	}
}

// An indexer that only implements the base interface returns the same pages.
func TestTxSearchPagesWithoutSearchPage(t *testing.T) {
	index := kv.NewTxIndex(dbm.NewMemDB())
	indexRandomTxs(t, index)
	paged := &Environment{TxIndexer: index}
	base := &Environment{TxIndexer: struct{ txindex.TxIndexer }{index}}
	perPage := 50
	for _, order := range []string{"asc", "desc"} {
		first, err := paged.TxSearch(&rpctypes.Context{}, "transfer.amount >= 10", false, nil, &perPage, order)
		require.NoError(t, err)
		require.Greater(t, first.TotalCount, perPage)
		for page := 0; page <= first.TotalCount/perPage+2; page++ {
			want, wantErr := paged.TxSearch(&rpctypes.Context{}, "transfer.amount >= 10", false, &page, &perPage, order)
			got, err := base.TxSearch(&rpctypes.Context{}, "transfer.amount >= 10", false, &page, &perPage, order)
			require.Equal(t, wantErr, err)
			require.Equal(t, want, got)
		}
	}
}

// heapProbe measures the live heap when a search makes its nth point read.
type heapProbe struct {
	dbm.DB
	countdown int
	live      uint64
}

func (p *heapProbe) Get(key []byte) ([]byte, error) {
	p.countdown--
	if p.countdown == 0 {
		p.live = liveHeap()
	}
	return p.DB.Get(key)
}

func liveHeap() uint64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

// BenchmarkTxSearchPage requests the newest 30 transactions while the number of
// matching transactions grows tenfold. Each stored receipt is about 4 KiB.
// The live-B metric is the heap that one request holds while it checks its last
// match.
func BenchmarkTxSearchPage(b *testing.B) {
	for _, matches := range []int{1_000, 10_000} {
		levelDB, err := dbm.NewGoLevelDB("tx_index", b.TempDir())
		require.NoError(b, err)
		defer levelDB.Close()
		db := &heapProbe{DB: levelDB}
		index := kv.NewTxIndex(db)
		const perBlock = 100
		for height := 1; height <= matches/perBlock; height++ {
			batch := txindex.NewBatch(perBlock)
			for i := range uint32(perBlock) {
				seed := fmt.Sprintf("%d-%d", height, i)
				event := searchEvent("message", "action", "send", "sender", seed)
				for j := range 30 {
					event.Attributes = append(event.Attributes, abci.EventAttribute{
						Key: fmt.Sprintf("detail_%d", j), Value: fmt.Sprintf("%X", tmhash.Sum([]byte(fmt.Sprint(seed, j)))),
					})
				}
				require.NoError(b, batch.Add(&abci.TxResult{
					Height: int64(height), Index: i, Tx: []byte(seed), Result: abci.ExecTxResult{Events: []abci.Event{event}},
				}))
			}
			require.NoError(b, index.AddBatch(batch))
		}
		// Background compaction would otherwise add its allocations to the first case.
		require.NoError(b, db.Compact(nil, nil))
		env := &Environment{TxIndexer: index}
		for _, query := range []string{"message.action = 'send'", "tx.height > 0", "message.sender EXISTS"} {
			b.Run(fmt.Sprintf("%s/%d", strings.ReplaceAll(query, " ", "_"), matches), func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					result, err := env.TxSearch(&rpctypes.Context{}, query, false, nil, nil, "desc")
					require.NoError(b, err)
					require.Equal(b, matches, result.TotalCount)
				}
				b.StopTimer()
				before := liveHeap()
				db.countdown = matches
				_, err := env.TxSearch(&rpctypes.Context{}, query, false, nil, nil, "desc")
				require.NoError(b, err)
				b.ReportMetric(float64(db.live)-float64(before), "live-B")
			})
		}
	}
}
