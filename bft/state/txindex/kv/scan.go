package kv

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/state/indexer"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// cursorBatchSize caps how many entries a cursor reads per iterator open.
// Closing the iterator between batches ensures no DB iterator stays open across
// nested record reads or alongside another iterator, preventing RWMutex
// deadlocks on MemDB when a writer queues.
const cursorBatchSize = 256

func prefixRange(prefix []byte) (start, end []byte) {
	if len(prefix) == 0 {
		return nil, nil
	}
	start = bytes.Clone(prefix)
	end = bytes.Clone(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] < 0xff {
			end[i]++
			return start, end
		}
		end[i] = 0
	}
	return start, nil
}

// keyScan reads the index entries that satisfy one condition.
type keyScan struct {
	prefix []byte
	accept func(key []byte) bool
	// The accepted keys differ only in height, index and event sequence, so
	// every ordered scan visits transactions in the same key order.
	ordered bool
}

func conditionScan(c query.Condition, height int64) keyScan {
	scan := keyScan{prefix: startKey(c.CompositeKey), ordered: c.CompositeKey == types.TxHeightKey}
	switch c.Op {
	case query.OpEqual:
		scan.ordered = true
		scan.prefix = startKey(c.CompositeKey, c.Operand)
		if height > 0 {
			scan.prefix = startKey(c.CompositeKey, c.Operand, height)
		}
		operand := fmt.Sprint(c.Operand)
		// The prefix can also match values that continue after a slash.
		scan.accept = func(key []byte) bool {
			value, ok := indexedAttributeValue(key, c.CompositeKey)
			return ok && value == operand
		}
	case query.OpExists:
		scan.accept = func([]byte) bool { return true }
	case query.OpContains:
		scan.accept = func(key []byte) bool {
			value, ok := indexedAttributeValue(key, c.CompositeKey)
			return ok && strings.Contains(value, c.Operand.(string))
		}
	default:
		panic("other operators should be handled already")
	}
	return scan
}

func rangeScan(attribute string, qr indexer.HistoricalRange) keyScan {
	return keyScan{
		prefix:  startKey(attribute),
		ordered: attribute == types.TxHeightKey,
		accept: func(key []byte) bool {
			value, ok := indexedAttributeValue(key, attribute)
			return ok && qr.MatchWithTrimmedNumbers(value)
		},
	}
}

// matchCursor steps through the matches of one scan in bounded batches,
// closing its underlying DB iterator between batches.
type matchCursor struct {
	store      dbm.DB
	nextStart  []byte
	end        []byte
	scan       keyScan
	heightInfo HeightInfo

	buf      []eventMatch
	pos      int
	done     bool
	event    eventMatch
	hasEvent bool

	// The position that nextTx read. Replacing a block can leave entries for
	// more than one hash at the same position.
	tx     eventMatch
	hashes []string
}

func (txi *TxIndex) openCursor(scan keyScan, heightInfo HeightInfo) *matchCursor {
	start, end := prefixRange(scan.prefix)
	return &matchCursor{
		store:      txi.store,
		nextStart:  start,
		end:        end,
		scan:       scan,
		heightInfo: heightInfo,
	}
}

func (c *matchCursor) refill(ctx context.Context) {
	c.buf = c.buf[:0]
	c.pos = 0
	if c.done || ctx.Err() != nil {
		c.done = true
		return
	}

	it, err := c.store.Iterator(c.nextStart, c.end)
	if err != nil {
		panic(err)
	}
	defer it.Close()

	var lastKey []byte
	for ; ctx.Err() == nil && it.Valid(); it.Next() {
		key := it.Key()
		if !c.scan.accept(key) {
			continue
		}
		event, ok := eventMatchFromKey(key)
		if ok && checkHeightConditions(c.heightInfo, event.height) {
			event.hash = string(it.Value())
			c.buf = append(c.buf, event)
			if len(c.buf) == cursorBatchSize {
				lastKey = bytes.Clone(key)
				break
			}
		}
	}
	if err := it.Error(); err != nil {
		panic(err)
	}
	if ctx.Err() != nil || lastKey == nil {
		c.done = true
		return
	}
	c.nextStart = append(lastKey, 0)
	if c.end != nil && bytes.Compare(c.nextStart, c.end) >= 0 {
		c.done = true
	}
}

// nextEvent reads the next matching entry. Canceling the context ends the scan.
func (c *matchCursor) nextEvent(ctx context.Context) bool {
	c.hasEvent = false
	if ctx.Err() != nil {
		return false
	}
	if c.pos >= len(c.buf) {
		c.refill(ctx)
		if c.pos >= len(c.buf) || ctx.Err() != nil {
			return false
		}
	}
	c.event = c.buf[c.pos]
	c.pos++
	c.hasEvent = true
	return true
}

// nextTx reads the next position from an ordered scan. The caller must read the
// first event before the first call.
func (c *matchCursor) nextTx(ctx context.Context) bool {
	if !c.hasEvent {
		return false
	}
	c.tx = eventMatch{height: c.event.height, index: c.event.index}
	c.hashes = c.hashes[:0]
	for c.hasEvent && c.event.height == c.tx.height && c.event.index == c.tx.index {
		if !slices.Contains(c.hashes, c.event.hash) {
			c.hashes = append(c.hashes, c.event.hash)
		}
		c.nextEvent(ctx)
	}
	return true
}

// compareKeyOrder orders positions as index keys do, where 10 is before 9.
func compareKeyOrder(a, b eventMatch) int {
	if a.height != b.height {
		return cmp.Compare(strconv.FormatInt(a.height, 10), strconv.FormatInt(b.height, 10))
	}
	if a.index != b.index {
		return cmp.Compare(strconv.FormatUint(uint64(a.index), 10), strconv.FormatUint(uint64(b.index), 10))
	}
	return 0
}

// visitOrdered merges ordered scans and holds one batch of positions from each.
func (txi *TxIndex) visitOrdered(ctx context.Context, scans []keyScan, heightInfo HeightInfo, visit func(eventMatch) error) error {
	cursors := make([]*matchCursor, len(scans))
	for i, scan := range scans {
		cursors[i] = txi.openCursor(scan, heightInfo)
		cursors[i].nextEvent(ctx)
		if !cursors[i].nextTx(ctx) {
			return nil
		}
	}
	first, others := cursors[0], cursors[1:]
	for {
		for i := 0; i < len(others); {
			switch order := compareKeyOrder(others[i].tx, first.tx); {
			case order < 0:
				if !others[i].nextTx(ctx) {
					return nil
				}
			case order > 0:
				if !first.nextTx(ctx) {
					return nil
				}
				i = 0
			default:
				i++
			}
		}
		for _, hash := range first.hashes {
			if slices.ContainsFunc(others, func(c *matchCursor) bool { return !slices.Contains(c.hashes, hash) }) {
				continue
			}
			match := first.tx
			match.hash = hash
			if err := visit(match); err != nil {
				return err
			}
		}
		if !first.nextTx(ctx) {
			return nil
		}
	}
}

// visitUnordered intersects the scans in memory, because one transaction can
// appear under several attribute values. It holds positions but no receipts.
func (txi *TxIndex) visitUnordered(ctx context.Context, scans []keyScan, heightInfo HeightInfo, byTransaction bool, visit func(eventMatch) error) error {
	var matches map[eventMatch]struct{}
	for i, scan := range scans {
		found := make(map[eventMatch]struct{})
		cursor := txi.openCursor(scan, heightInfo)
		for cursor.nextEvent(ctx) {
			match := cursor.event
			if byTransaction {
				match.eventSeq = ""
			}
			if _, ok := matches[match]; ok || i == 0 {
				found[match] = struct{}{}
			}
		}
		matches = found
		if len(matches) == 0 {
			return nil
		}
	}
	if !byTransaction {
		txs := make(map[eventMatch]struct{})
		for match := range matches {
			match.eventSeq = ""
			txs[match] = struct{}{}
		}
		matches = txs
	}
	for match := range matches {
		if ctx.Err() != nil {
			return nil
		}
		if err := visit(match); err != nil {
			return err
		}
	}
	return nil
}
