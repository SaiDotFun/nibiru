package kv

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/cosmos/gogoproto/proto"

	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/state/indexer"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	tagKeySeparator     = "/"
	tagKeySeparatorRune = '/'
	eventSeqSeparator   = "$es$"
)

var _ txindex.TxIndexer = (*TxIndex)(nil)

// TxIndex is the simplest possible indexer, backed by key-value storage (levelDB).
type TxIndex struct {
	store dbm.DB
	// Number the events in the event list
	eventSeq int64
	// writeGen increments before and after every Index/AddBatch store commit so
	// searches can detect overlapping writes across iterator batches.
	writeGen atomic.Uint64
}

// NewTxIndex creates new KV indexer.
func NewTxIndex(store dbm.DB) *TxIndex {
	return &TxIndex{
		store: store,
	}
}

func (txi *TxIndex) SetLogger(log.Logger) {}

// Get gets transaction from the TxIndex storage and returns it or nil if the
// transaction is not found.
func (txi *TxIndex) Get(hash []byte) (*abci.TxResult, error) {
	if len(hash) == 0 {
		return nil, txindex.ErrorEmptyHash
	}

	rawBytes, err := txi.store.Get(hash)
	if err != nil {
		panic(err)
	}
	if rawBytes == nil {
		return nil, nil
	}

	txResult := new(abci.TxResult)
	err = proto.Unmarshal(rawBytes, txResult)
	if err != nil {
		return nil, fmt.Errorf("error reading TxResult: %v", err)
	}

	return txResult, nil
}

// AddBatch indexes a batch of transactions using the given list of events. Each
// key that indexed from the tx's events is a composite of the event type and
// the respective attribute's key delimited by a "." (eg. "account.number").
// Any event with an empty type is not indexed.
func (txi *TxIndex) AddBatch(b *txindex.Batch) error {
	storeBatch := txi.store.NewBatch()
	defer storeBatch.Close()

	for _, result := range b.Ops {
		hash := types.Tx(result.Tx).Hash()

		// index tx by events
		err := txi.indexEvents(result, hash, storeBatch)
		if err != nil {
			return err
		}

		// index by height (always)
		err = storeBatch.Set(keyForHeight(result), hash)
		if err != nil {
			return err
		}

		rawBytes, err := proto.Marshal(result)
		if err != nil {
			return err
		}
		// index by hash (always)
		err = storeBatch.Set(hash, rawBytes)
		if err != nil {
			return err
		}
	}

	txi.writeGen.Add(1)
	err := storeBatch.WriteSync()
	txi.writeGen.Add(1)
	return err
}

// Index indexes a single transaction using the given list of events. Each key
// that indexed from the tx's events is a composite of the event type and the
// respective attribute's key delimited by a "." (eg. "account.number").
// Any event with an empty type is not indexed.
//
// If a transaction is indexed with the same hash as a previous transaction, it will
// be overwritten unless the tx result was NOT OK and the prior result was OK i.e.
// more transactions that successfully executed overwrite transactions that failed
// or successful yet older transactions.
func (txi *TxIndex) Index(result *abci.TxResult) error {
	b := txi.store.NewBatch()
	defer b.Close()

	hash := types.Tx(result.Tx).Hash()

	if !result.Result.IsOK() {
		oldResult, err := txi.Get(hash)
		if err != nil {
			return err
		}

		// if the new transaction failed and it's already indexed in an older block and was successful
		// we skip it as we want users to get the older successful transaction when they query.
		if oldResult != nil && oldResult.Result.Code == abci.CodeTypeOK {
			return nil
		}
	}

	// index tx by events
	err := txi.indexEvents(result, hash, b)
	if err != nil {
		return err
	}

	// index by height (always)
	err = b.Set(keyForHeight(result), hash)
	if err != nil {
		return err
	}

	rawBytes, err := proto.Marshal(result)
	if err != nil {
		return err
	}
	// index by hash (always)
	err = b.Set(hash, rawBytes)
	if err != nil {
		return err
	}

	txi.writeGen.Add(1)
	err = b.WriteSync()
	txi.writeGen.Add(1)
	return err
}

func (txi *TxIndex) indexEvents(result *abci.TxResult, hash []byte, store dbm.Batch) error {
	for _, event := range result.Result.Events {
		txi.eventSeq++
		// only index events with a non-empty type
		if len(event.Type) == 0 {
			continue
		}

		for _, attr := range event.Attributes {
			if len(attr.Key) == 0 {
				continue
			}

			// index if `index: true` is set
			compositeTag := fmt.Sprintf("%s.%s", event.Type, attr.Key)
			// ensure event does not conflict with a reserved prefix key
			if compositeTag == types.TxHashKey || compositeTag == types.TxHeightKey {
				return fmt.Errorf("event type and attribute key \"%s\" is reserved; please use a different key", compositeTag)
			}
			if attr.GetIndex() {
				err := store.Set(keyForEvent(compositeTag, attr.Value, result, txi.eventSeq), hash)
				if err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// Search returns every transaction for which one event satisfies all of the
// event conditions in the query, in block order.
//
// It breaks the query into conditions (like "tx.height > 5"). For each
// condition, it queries the DB index. A hash-only query uses direct lookup.
// Other conditions use the event and height indexes, and any hash condition
// further restricts their matches. Providing both bounds for a range can
// reduce the scan.
//
// Search will exit early and return any result fetched so far,
// when a message is received on the context chan.
func (txi *TxIndex) Search(ctx context.Context, q *query.Query) ([]*abci.TxResult, error) {
	results, _, err := txi.search(ctx, q, false, Page{Number: 1, Size: math.MaxInt})
	return results, err
}

// SearchPage returns one page of matching transactions and the total number of
// matches. Conditions can match different indexed events within the same
// transaction inclusion. Only the receipts on the page are decoded.
func (txi *TxIndex) SearchPage(ctx context.Context, q *query.Query, page Page) ([]*abci.TxResult, int, error) {
	return txi.search(ctx, q, true, page)
}

const maxConcurrentSearchRetries = 2

func (txi *TxIndex) search(ctx context.Context, q *query.Query, byTransaction bool, page Page) ([]*abci.TxResult, int, error) {
	conditions, err := q.ConditionsWithExactDecimals()
	if err != nil {
		return nil, 0, fmt.Errorf("error during parsing conditions from query: %w", err)
	}
	for attempt := 0; ; attempt++ {
		startGen := txi.writeGen.Load()
		collector := newPageCollector(page)
		visit := collector.add
		if attempt >= maxConcurrentSearchRetries {
			// Bounded fallback under sustained concurrent writes: deduplicate
			// accepted hashes so a repeated transaction cannot be counted twice.
			seen := make(map[string]struct{})
			visit = func(match eventMatch) {
				if _, dup := seen[match.hash]; dup {
					return
				}
				seen[match.hash] = struct{}{}
				collector.add(match)
			}
		}
		if err := txi.visitMatches(ctx, slices.Clone(conditions), byTransaction, visit); err != nil {
			return nil, 0, err
		}
		if attempt < maxConcurrentSearchRetries && ctx.Err() == nil {
			endGen := txi.writeGen.Load()
			if startGen&1 != 0 || endGen != startGen {
				continue
			}
		}
		return txi.loadPage(ctx, collector, false)
	}
}

// visitMatches calls visit once for each matching transaction, in no particular
// order. A repeated transaction matches only at the position of its receipt.
func (txi *TxIndex) visitMatches(ctx context.Context, conditions []query.Condition, byTransaction bool, visit func(eventMatch)) error {
	if ctx.Err() != nil {
		return nil
	}

	hash, conditions, conflicting, err := extractHashFilter(conditions)
	if err != nil {
		return fmt.Errorf("error during searching for a hash in the query: %w", err)
	}
	conditions, heightRange, err := indexer.ExtractHeightFilter(conditions, types.TxHeightKey)
	if err != nil {
		return err
	}
	ranges, rangeIndexes, err := indexer.CollectHistoricalRanges(conditions)
	if err != nil {
		return err
	}
	if conflicting {
		return nil
	}
	heightInfo := HeightInfo{heightRange: heightRange}
	var hashResult *abci.TxResult
	if hash != nil {
		hashResult, err = txi.Get(hash)
		if err != nil {
			return fmt.Errorf("error while retrieving the result: %w", err)
		}
		if hashResult == nil || !checkHeightConditions(heightInfo, hashResult.Height) {
			return nil
		}
		if len(conditions) == 0 {
			visit(eventMatch{hash: string(hash), height: hashResult.Height, index: hashResult.Index})
			return nil
		}
		// Only event entries at the known transaction height can match the hash.
		heightInfo.height = hashResult.Height
	}
	lower, _ := heightRange.LowerBound.(*big.Int)
	upper, _ := heightRange.UpperBound.(*big.Int)
	exactHeight := false
	if lower != nil && upper != nil {
		switch lower.Cmp(upper) {
		case 1:
			return nil
		case 0:
			exactHeight = true
			if lower.IsInt64() {
				heightInfo.height = lower.Int64()
			}
		}
	}

	// Build exact attribute predicates before adding any synthetic height-only
	// scan. A height-only query has no event predicates to check against receipts.
	predicates := buildAttrPredicates(conditions, ranges, rangeIndexes)

	// Height bounds narrow event matches. A height-only query uses the height index.
	if len(conditions) == 0 && heightRange.Key != "" {
		if exactHeight {
			conditions = append(conditions, query.Condition{CompositeKey: types.TxHeightKey, Op: query.OpEqual, Operand: lower})
		} else {
			ranges[types.TxHeightKey] = indexer.IntegerHistoricalRange(heightRange)
		}
	}

	scans := make([]keyScan, 0, len(ranges)+len(conditions))
	for attribute, qr := range ranges {
		scans = append(scans, rangeScan(attribute, qr))
	}
	for i, c := range conditions {
		if !intInSlice(i, rangeIndexes) {
			scans = append(scans, conditionScan(c, heightInfo.height))
		}
	}
	if len(scans) == 0 {
		return nil
	}

	visitCurrent := func(match eventMatch) error {
		if hashResult != nil {
			if match.hash != string(hash) || !match.matchesReceipt(hashResult) {
				return nil
			}
			if len(predicates) > 0 && !receiptEventsMatch(hashResult.Result.Events, predicates, byTransaction) {
				return nil
			}
			visit(match)
			return nil
		}
		matched, err := txi.matchStoredReceipt(match, predicates, byTransaction)
		if err != nil {
			return fmt.Errorf("failed to get Tx{%X}: %w", match.hash, err)
		}
		if matched {
			visit(match)
		}
		return nil
	}
	if byTransaction && !slices.ContainsFunc(scans, func(s keyScan) bool { return !s.ordered }) {
		return txi.visitOrdered(ctx, scans, heightInfo, visitCurrent)
	}
	return txi.visitUnordered(ctx, scans, heightInfo, byTransaction, visitCurrent)
}

func extractHashFilter(conditions []query.Condition) (hash []byte, remaining []query.Condition, conflicting bool, err error) {
	remaining = conditions[:0]
	for _, c := range conditions {
		if c.CompositeKey != types.TxHashKey {
			remaining = append(remaining, c)
			continue
		}
		value, ok := c.Operand.(string)
		if c.Op != query.OpEqual || !ok {
			return nil, nil, false, errors.New("tx.hash requires equality with a quoted hexadecimal hash")
		}
		decoded, err := hex.DecodeString(value)
		if err != nil {
			return nil, nil, false, err
		}
		if hash != nil && !bytes.Equal(hash, decoded) {
			conflicting = true
		}
		hash = decoded
	}
	return hash, remaining, conflicting, nil
}

// eventMatch identifies an event within one inclusion of a transaction.
type eventMatch struct {
	hash     string
	height   int64
	index    uint32
	eventSeq string
}

func (m eventMatch) matchesReceipt(result *abci.TxResult) bool {
	return result != nil && m.height == result.Height && m.index == result.Index
}

// Keys

// eventMatchFromKey reads the height and index from the suffix because attribute
// values can contain slashes. Legacy keys have no event sequence.
func eventMatchFromKey(key []byte) (eventMatch, bool) {
	end := bytes.LastIndexByte(key, tagKeySeparatorRune)
	if end < 1 {
		return eventMatch{}, false
	}
	start := bytes.LastIndexByte(key[:end], tagKeySeparatorRune)
	if start < 0 {
		return eventMatch{}, false
	}
	height, err := strconv.ParseInt(string(key[start+1:end]), 10, 64)
	if err != nil {
		return eventMatch{}, false
	}

	indexText, eventSeq, hasSeq := strings.Cut(string(key[end+1:]), eventSeqSeparator)
	index, err := strconv.ParseUint(indexText, 10, 32)
	if err != nil {
		return eventMatch{}, false
	}
	if !hasSeq {
		eventSeq = "0"
	}
	return eventMatch{height: height, index: uint32(index), eventSeq: eventSeq}, true
}

// indexedAttributeValue reads the literal value from a key scanned under the
// given composite key. Values can contain slashes and whitespace.
func indexedAttributeValue(key []byte, compositeKey string) (string, bool) {
	valueStart := len(compositeKey) + len(tagKeySeparator)
	indexStart := bytes.LastIndexByte(key, tagKeySeparatorRune)
	if indexStart < valueStart {
		return "", false
	}
	valueEnd := bytes.LastIndexByte(key[:indexStart], tagKeySeparatorRune)
	if valueEnd < valueStart {
		return "", false
	}
	return string(key[valueStart:valueEnd]), true
}

func keyForEvent(key string, value string, result *abci.TxResult, eventSeq int64) []byte {
	return []byte(fmt.Sprintf("%s/%s/%d/%d%s",
		key,
		value,
		result.Height,
		result.Index,
		eventSeqSeparator+strconv.FormatInt(eventSeq, 10),
	))
}

func keyForHeight(result *abci.TxResult) []byte {
	return []byte(fmt.Sprintf("%s/%d/%d/%d%s",
		types.TxHeightKey,
		result.Height,
		result.Height,
		result.Index,
		// Added to facilitate having the eventSeq in event keys
		// Otherwise queries break expecting 5 entries
		eventSeqSeparator+"0",
	))
}

func startKey(fields ...interface{}) []byte {
	var b bytes.Buffer
	for _, f := range fields {
		b.Write([]byte(fmt.Sprintf("%v", f) + tagKeySeparator))
	}
	return b.Bytes()
}

func checkBounds(ranges indexer.QueryRange, v *big.Int) bool {
	include := true
	lowerBound := ranges.LowerBoundValue()
	upperBound := ranges.UpperBoundValue()
	if lowerBound != nil && v.Cmp(lowerBound.(*big.Int)) == -1 {
		include = false
	}

	if upperBound != nil && v.Cmp(upperBound.(*big.Int)) == 1 {
		include = false
	}

	return include
}
