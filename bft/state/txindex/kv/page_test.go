package kv

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	db "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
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

// A search reads each match once to check its position (and raw attributes when
// event predicates are present), and reads it again only to decode receipts on
// the requested page. Only receipts on the page may be read twice.
func TestSearchLoadsOnlyPageReceipts(t *testing.T) {
	const (
		matches   = 500
		pageSize  = 10
		msgSend   = "/cosmos.bank.v1beta1.MsgSend"
		ibcAmount = "100ibc/27394FB092D2ECCD56123C74F36E4C1F926001CEADA9CA97EA622B25F41E5EB2"
		tfAmount  = "500tf/nibi1contract/uusd"
	)
	store := &readCounter{DB: db.NewMemDB()}
	idx := NewTxIndex(store)
	for height := int64(1); height <= matches; height++ {
		require.NoError(t, idx.Index(&abci.TxResult{
			Height: height,
			Tx:     types.Tx(fmt.Sprintf("tx-%d", height)),
			Result: abci.ExecTxResult{Events: []abci.Event{
				{
					Type: "message",
					Attributes: []abci.EventAttribute{
						{Key: "action", Value: msgSend, Index: true},
					},
				},
				{
					Type: "transfer",
					Attributes: []abci.EventAttribute{
						{Key: "amount", Value: ibcAmount, Index: true},
						{Key: "amount", Value: tfAmount, Index: true},
					},
				},
				{
					Type: "memo",
					Attributes: []abci.EventAttribute{
						{Key: "label/desk", Value: "9", Index: true},
					},
				},
			}},
		}))
	}
	for name, search := range map[string]func(Page) ([]*abci.TxResult, int, error){
		"cosmos type url equality": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchPage(t.Context(), query.MustParse(fmt.Sprintf("message.action = '%s'", msgSend)), page)
		},
		"ibc denom equality": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchPage(t.Context(), query.MustParse(fmt.Sprintf("transfer.amount = '%s'", ibcAmount)), page)
		},
		"token factory denom equality": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchPage(t.Context(), query.MustParse(fmt.Sprintf("transfer.amount = '%s'", tfAmount)), page)
		},
		"slash key equality": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchPage(t.Context(), query.MustParse("memo.label/desk = 9"), page)
		},
		"slash key range": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchPage(t.Context(), query.MustParse("memo.label/desk > 8"), page)
		},
		"slash multi condition": func(page Page) ([]*abci.TxResult, int, error) {
			return idx.SearchPage(t.Context(), query.MustParse(fmt.Sprintf("message.action = '%s' AND transfer.amount CONTAINS 'tf/'", msgSend)), page)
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

// queuedWriterDB triggers a concurrent MemDB write right before a targeted read
// or iterator open. If the caller still holds an active MemDB iterator with
// more than 64 buffered entries, Go's writer-preferring RWMutex deadlocks the
// nested read or second iterator against the queued writer.
type queuedWriterDB struct {
	db.DB
	hookOnGet  bool
	hookOnIter int

	mu        sync.Mutex
	iterCalls int
	triggered bool
	writeDone chan error
}

func (d *queuedWriterDB) maybeQueueWriter() {
	d.mu.Lock()
	if d.triggered {
		d.mu.Unlock()
		return
	}
	d.triggered = true
	d.mu.Unlock()

	started := make(chan struct{})
	go func() {
		close(started)
		d.writeDone <- d.DB.Set([]byte("concurrent-writer-probe"), []byte("1"))
	}()
	<-started
	time.Sleep(15 * time.Millisecond)
}

func (d *queuedWriterDB) Get(key []byte) ([]byte, error) {
	if d.hookOnGet {
		d.maybeQueueWriter()
	}
	return d.DB.Get(key)
}

func (d *queuedWriterDB) Iterator(start, end []byte) (db.Iterator, error) {
	if d.hookOnIter > 0 {
		d.mu.Lock()
		d.iterCalls++
		hit := d.iterCalls == d.hookOnIter
		d.mu.Unlock()
		if hit {
			d.maybeQueueWriter()
		}
	}
	return d.DB.Iterator(start, end)
}

func TestSearchMemDBNoDeadlockWithQueuedWriter(t *testing.T) {
	// Exceed both MemDB's 64-entry iterator channel buffer and cursorBatchSize
	// (256) so searches span multiple iterator batches while a writer queues.
	const matches = 600
	seedStore := func(t *testing.T) db.DB {
		t.Helper()
		mem := db.NewMemDB()
		idx := NewTxIndex(mem)
		for height := int64(1); height <= matches; height++ {
			require.NoError(t, idx.Index(&abci.TxResult{
				Height: height,
				Tx:     types.Tx(fmt.Sprintf("tx-%d", height)),
				Result: abci.ExecTxResult{Events: []abci.Event{{
					Type: "message",
					Attributes: []abci.EventAttribute{
						{Key: "action", Value: "send", Index: true},
						{Key: "sender", Value: "alice", Index: true},
					},
				}}},
			}))
		}
		return mem
	}

	actionEq := "send"
	for _, tc := range []struct {
		name       string
		hookOnGet  bool
		hookOnIter int
		search     func(idx *TxIndex) ([]*abci.TxResult, int, error)
	}{
		{
			name:      "ordered single scan nested Get",
			hookOnGet: true,
			search: func(idx *TxIndex) ([]*abci.TxResult, int, error) {
				return idx.SearchPage(t.Context(), query.MustParse("message.action = 'send'"), Page{Number: 1, Size: 10})
			},
		},
		{
			name:      "ordered multi scan nested Get",
			hookOnGet: true,
			search: func(idx *TxIndex) ([]*abci.TxResult, int, error) {
				return idx.SearchPage(t.Context(), query.MustParse("message.action = 'send' AND message.sender = 'alice'"), Page{Number: 1, Size: 10})
			},
		},
		{
			name:       "ordered multi scan second iterator",
			hookOnIter: 2,
			search: func(idx *TxIndex) ([]*abci.TxResult, int, error) {
				return idx.SearchPage(t.Context(), query.MustParse("message.action = 'send' AND message.sender = 'alice'"), Page{Number: 1, Size: 10})
			},
		},
		{
			name:      "structured filter nested Get",
			hookOnGet: true,
			search: func(idx *TxIndex) ([]*abci.TxResult, int, error) {
				return idx.SearchFilter(t.Context(), SearchFilter{
					Events: []EventGroupFilter{{
						Type:       "message",
						Attributes: []eventsearch.AttributeFilter{{Key: "action", Eq: &actionEq}},
					}},
				}, Page{Number: 1, Size: 10})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &queuedWriterDB{
				DB:         seedStore(t),
				hookOnGet:  tc.hookOnGet,
				hookOnIter: tc.hookOnIter,
				writeDone:  make(chan error, 1),
			}
			idx := NewTxIndex(store)

			type searchResult struct {
				txs   []*abci.TxResult
				total int
				err   error
			}
			done := make(chan searchResult, 1)
			go func() {
				txs, total, err := tc.search(idx)
				done <- searchResult{txs: txs, total: total, err: err}
			}()

			select {
			case res := <-done:
				require.NoError(t, res.err)
				require.Equal(t, matches, res.total)
				require.Len(t, res.txs, 10)
			case <-time.After(2 * time.Second):
				t.Fatalf("deadlock: %s blocked with a queued MemDB writer", tc.name)
			}

			select {
			case err := <-store.writeDone:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatalf("deadlock: queued MemDB writer did not complete")
			}
		})
	}
}

func TestSearchConcurrentWritesAndSearches(t *testing.T) {
	idx := NewTxIndex(db.NewMemDB())
	const initialBlocks = 150
	for height := int64(1); height <= initialBlocks; height++ {
		require.NoError(t, idx.Index(&abci.TxResult{
			Height: height,
			Tx:     types.Tx(fmt.Sprintf("seed-%d", height)),
			Result: abci.ExecTxResult{Events: []abci.Event{{
				Type: "message",
				Attributes: []abci.EventAttribute{
					{Key: "action", Value: "send", Index: true},
					{Key: "sender", Value: "alice", Index: true},
				},
			}}},
		}))
	}

	var writerDone atomic.Bool
	errCh := make(chan error, 8)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer writerDone.Store(true)
		for height := int64(initialBlocks + 1); height <= initialBlocks+150; height++ {
			batch := txindex.NewBatch(2)
			for i := range uint32(2) {
				tx := types.Tx(fmt.Sprintf("live-%d-%d", height, i))
				if i == 1 && height%5 == 0 {
					tx = types.Tx(fmt.Sprintf("seed-%d", height%initialBlocks+1))
				}
				if err := batch.Add(&abci.TxResult{
					Height: height,
					Index:  i,
					Tx:     tx,
					Result: abci.ExecTxResult{Events: []abci.Event{{
						Type: "message",
						Attributes: []abci.EventAttribute{
							{Key: "action", Value: "send", Index: true},
							{Key: "sender", Value: "alice", Index: true},
						},
					}}},
				}); err != nil {
					errCh <- err
					return
				}
			}
			if err := idx.AddBatch(batch); err != nil {
				errCh <- err
				return
			}
		}
	}()

	actionEq := "send"
	readers := []func() error{
		func() error {
			_, total, err := idx.SearchPage(t.Context(), query.MustParse("message.action = 'send'"), Page{Number: 1, Size: 15, Descending: true})
			if err != nil {
				return err
			}
			if total < initialBlocks-30 {
				return fmt.Errorf("unexpected low total %d", total)
			}
			return nil
		},
		func() error {
			_, total, err := idx.SearchPage(t.Context(), query.MustParse("message.action = 'send' AND message.sender = 'alice'"), Page{Number: 2, Size: 20})
			if err != nil {
				return err
			}
			if total < initialBlocks-30 {
				return fmt.Errorf("unexpected low total %d", total)
			}
			return nil
		},
		func() error {
			_, total, err := idx.SearchPage(t.Context(), query.MustParse("message.action EXISTS AND tx.height > 10"), Page{Number: 1, Size: 10, Descending: true})
			if err != nil {
				return err
			}
			if total == 0 {
				return fmt.Errorf("expected matches for EXISTS query")
			}
			return nil
		},
		func() error {
			_, total, err := idx.SearchFilter(t.Context(), SearchFilter{
				Events: []EventGroupFilter{{
					Type:       "message",
					Attributes: []eventsearch.AttributeFilter{{Key: "action", Eq: &actionEq}},
				}},
			}, Page{Number: 1, Size: 10, Descending: true})
			if err != nil {
				return err
			}
			if total < initialBlocks-30 {
				return fmt.Errorf("unexpected low filter total %d", total)
			}
			return nil
		},
	}

	for _, run := range readers {
		wg.Add(1)
		go func(fn func() error) {
			defer wg.Done()
			for !writerDone.Load() {
				if err := fn(); err != nil {
					errCh <- err
					return
				}
			}
		}(run)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock: concurrent index writes and searches timed out")
	}
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
}

// TestSearchTxHeightExistsAndContainsPrefixCollision checks that an event
// attribute whose index key shares the tx.height/ prefix (type "tx", key
// "height/foo") does not duplicate a transaction under tx.height EXISTS or
// CONTAINS.
func TestSearchTxHeightExistsAndContainsPrefixCollision(t *testing.T) {
	idx := NewTxIndex(db.NewMemDB())
	tx1 := &abci.TxResult{
		Height: 1,
		Tx:     types.Tx("tx-1"),
		Result: abci.ExecTxResult{Events: []abci.Event{{
			Type:       "tx",
			Attributes: []abci.EventAttribute{{Key: "height/foo", Value: "bar", Index: true}},
		}}},
	}
	tx2 := &abci.TxResult{
		Height: 2,
		Tx:     types.Tx("tx-2"),
	}
	require.NoError(t, idx.Index(tx1))
	require.NoError(t, idx.Index(tx2))

	for _, tc := range []struct {
		query   string
		heights []int64
	}{
		{"tx.height EXISTS", []int64{1, 2}},
		{"tx.height CONTAINS '1'", []int64{1}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			results, total, err := idx.SearchPage(t.Context(), query.MustParse(tc.query), Page{Number: 1, Size: 10})
			require.NoError(t, err)
			require.Equal(t, len(tc.heights), total)
			require.Len(t, results, len(tc.heights))
			for i, h := range tc.heights {
				require.EqualValues(t, h, results[i].Height)
			}

			unpaged, err := idx.Search(t.Context(), query.MustParse(tc.query))
			require.NoError(t, err)
			require.Len(t, unpaged, len(tc.heights))
			for i, h := range tc.heights {
				require.EqualValues(t, h, unpaged[i].Height)
			}
		})
	}
}

type hookDB struct {
	db.DB
	onGet  func(call int)
	onIter func(call int)

	getCalls  atomic.Int64
	iterCalls atomic.Int64
}

func (h *hookDB) Get(key []byte) ([]byte, error) {
	n := int(h.getCalls.Add(1))
	if h.onGet != nil {
		h.onGet(n)
	}
	return h.DB.Get(key)
}

func (h *hookDB) Iterator(start, end []byte) (db.Iterator, error) {
	n := int(h.iterCalls.Add(1))
	if h.onIter != nil {
		h.onIter(n)
	}
	return h.DB.Iterator(start, end)
}

// TestSearchRepeatedTxAcrossBatchBoundary checks that repeating a transaction
// between iterator batches never counts the same hash twice or admits an
// invalid page.
func TestSearchRepeatedTxAcrossBatchBoundary(t *testing.T) {
	const count = 600
	newSeeded := func(t *testing.T) (*TxIndex, *hookDB) {
		t.Helper()
		store := &hookDB{DB: db.NewMemDB()}
		idx := NewTxIndex(store)
		for height := int64(1000); height < 1000+count; height++ {
			require.NoError(t, idx.Index(&abci.TxResult{
				Height: height,
				Tx:     types.Tx(fmt.Sprintf("tx-%d", height)),
				Result: abci.ExecTxResult{Events: []abci.Event{{
					Type:       "message",
					Attributes: []abci.EventAttribute{{Key: "action", Value: "send", Index: true}},
				}}},
			}))
		}
		return idx, store
	}

	t.Run("single repeat triggers clean retry", func(t *testing.T) {
		idx, store := newSeeded(t)
		var repeated atomic.Bool
		store.onIter = func(call int) {
			if call == 2 && repeated.CompareAndSwap(false, true) {
				require.NoError(t, idx.Index(&abci.TxResult{
					Height: 1600,
					Tx:     types.Tx("tx-1000"),
					Result: abci.ExecTxResult{Events: []abci.Event{{
						Type:       "message",
						Attributes: []abci.EventAttribute{{Key: "action", Value: "send", Index: true}},
					}}},
				}))
			}
		}

		results, total, err := idx.SearchPage(t.Context(), query.MustParse("message.action = 'send'"), Page{Number: 7, Size: 100})
		require.NoError(t, err)
		require.True(t, repeated.Load())
		require.Equal(t, count, total)
		require.Empty(t, results)

		results, total, err = idx.SearchPage(t.Context(), query.MustParse("message.action = 'send'"), Page{Number: 6, Size: 100})
		require.NoError(t, err)
		require.Equal(t, count, total)
		require.Len(t, results, 100)
		require.EqualValues(t, 1600, results[99].Height)
	})

	t.Run("sustained repeats use bounded deduplicating fallback", func(t *testing.T) {
		idx, store := newSeeded(t)
		var nextHeight atomic.Int64
		nextHeight.Store(1600)
		store.onIter = func(call int) {
			// Inject a distinct first-batch repeat on every second iterator open
			// across retries so the final deduplicating fallback sees a live
			// cross-batch move of a hash it already counted in batch 1.
			if call%3 == 2 {
				h := nextHeight.Add(1)
				require.NoError(t, idx.Index(&abci.TxResult{
					Height: h,
					Tx:     types.Tx(fmt.Sprintf("tx-%d", 1000+call/3)),
					Result: abci.ExecTxResult{Events: []abci.Event{{
						Type:       "message",
						Attributes: []abci.EventAttribute{{Key: "action", Value: "send", Index: true}},
					}}},
				}))
			}
		}

		results, total, err := idx.SearchPage(t.Context(), query.MustParse("message.action = 'send'"), Page{Number: 7, Size: 100})
		require.NoError(t, err)
		require.Equal(t, count, total)
		require.Empty(t, results)
		require.GreaterOrEqual(t, nextHeight.Load(), int64(1602))
	})
}

func TestSearchLoadPageHonorsCancellation(t *testing.T) {
	t.Run("SearchFilter returns context error during loadPage", func(t *testing.T) {
		const matches = 600
		store := &hookDB{DB: db.NewMemDB()}
		idx := NewTxIndex(store)
		for height := int64(1); height <= matches; height++ {
			require.NoError(t, idx.Index(&abci.TxResult{
				Height: height,
				Tx:     types.Tx(fmt.Sprintf("tx-%d", height)),
			}))
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store.getCalls.Store(0)
		store.onGet = func(call int) {
			if call == matches+1 {
				cancel()
			}
		}

		results, total, err := idx.SearchFilter(ctx, SearchFilter{MinHeight: 1, MaxHeight: matches}, Page{Number: 1, Size: 100})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, results)
		require.Zero(t, total)
		require.EqualValues(t, matches+1, store.getCalls.Load())
	})

	t.Run("Search preserves partial results on cancel during loadPage", func(t *testing.T) {
		const matches = 200
		store := &hookDB{DB: db.NewMemDB()}
		idx := NewTxIndex(store)
		for height := int64(1); height <= matches; height++ {
			require.NoError(t, idx.Index(&abci.TxResult{
				Height: height,
				Tx:     types.Tx(fmt.Sprintf("tx-%d", height)),
				Result: abci.ExecTxResult{Events: []abci.Event{{
					Type:       "message",
					Attributes: []abci.EventAttribute{{Key: "action", Value: "send", Index: true}},
				}}},
			}))
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store.getCalls.Store(0)
		store.onGet = func(call int) {
			if call == matches+5 {
				cancel()
			}
		}

		results, err := idx.Search(ctx, query.MustParse("message.action = 'send'"))
		require.NoError(t, err)
		require.Len(t, results, 5)
		require.EqualValues(t, matches+5, store.getCalls.Load())
	})

	t.Run("SearchPage skips loadPage when canceled before sorting", func(t *testing.T) {
		const matches = 100
		store := &hookDB{DB: db.NewMemDB()}
		idx := NewTxIndex(store)
		for height := int64(1); height <= matches; height++ {
			require.NoError(t, idx.Index(&abci.TxResult{
				Height: height,
				Tx:     types.Tx(fmt.Sprintf("tx-%d", height)),
				Result: abci.ExecTxResult{Events: []abci.Event{{
					Type:       "message",
					Attributes: []abci.EventAttribute{{Key: "action", Value: "send", Index: true}},
				}}},
			}))
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store.getCalls.Store(0)
		store.onGet = func(call int) {
			if call == matches {
				cancel()
			}
		}

		results, _, err := idx.SearchPage(ctx, query.MustParse("message.action = 'send'"), Page{Number: 1, Size: 50})
		require.NoError(t, err)
		require.Empty(t, results)
		require.EqualValues(t, matches, store.getCalls.Load())
	})
}
