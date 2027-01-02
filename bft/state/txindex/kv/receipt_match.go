package kv

import (
	"bytes"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/state/indexer"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// attrPredicate checks one event attribute condition against an indexed
// transaction receipt. An index key joins attribute key and value with a slash,
// so the index scan narrows candidates and attrPredicate confirms exact
// attribute boundaries directly on the stored protobuf record without
// unmarshaling the receipt.
type attrPredicate struct {
	compositeKey string
	op           query.Operator
	operand      string
	operandBytes []byte
	hasRange     bool
	rangeMatch   indexer.HistoricalRange
}

func buildAttrPredicates(
	conditions []query.Condition,
	ranges map[string]indexer.HistoricalRange,
	rangeIndexes []int,
) []attrPredicate {
	predicates := make([]attrPredicate, 0, len(conditions)+len(ranges))
	for i, c := range conditions {
		if intInSlice(i, rangeIndexes) || c.CompositeKey == types.TxHeightKey {
			continue
		}
		p := attrPredicate{compositeKey: c.CompositeKey, op: c.Op}
		switch c.Op {
		case query.OpEqual:
			p.operand = fmt.Sprint(c.Operand)
		case query.OpContains:
			p.operandBytes = []byte(c.Operand.(string))
		}
		predicates = append(predicates, p)
	}
	for attribute, qr := range ranges {
		if attribute == types.TxHeightKey {
			continue
		}
		predicates = append(predicates, attrPredicate{
			compositeKey: attribute,
			hasRange:     true,
			rangeMatch:   qr,
		})
	}
	return predicates
}

func (p attrPredicate) eventTypeMatches(eventType []byte) bool {
	return len(eventType) > 0 &&
		len(eventType)+1 < len(p.compositeKey) &&
		p.compositeKey[len(eventType)] == '.' &&
		string(eventType) == p.compositeKey[:len(eventType)]
}

func (p attrPredicate) matchesRaw(eventType, attrKey, attrValue []byte) bool {
	if len(eventType) == 0 || len(attrKey) == 0 ||
		len(eventType)+1+len(attrKey) != len(p.compositeKey) ||
		p.compositeKey[len(eventType)] != '.' ||
		string(eventType) != p.compositeKey[:len(eventType)] ||
		string(attrKey) != p.compositeKey[len(eventType)+1:] {
		return false
	}
	if p.hasRange {
		return p.rangeMatch.MatchWithTrimmedNumbers(string(attrValue))
	}
	switch p.op {
	case query.OpEqual:
		return string(attrValue) == p.operand
	case query.OpContains:
		return bytes.Contains(attrValue, p.operandBytes)
	case query.OpExists:
		return true
	default:
		return false
	}
}

func (p attrPredicate) matchesAttr(eventType string, attr abci.EventAttribute) bool {
	if !attr.Index || len(eventType) == 0 || len(attr.Key) == 0 ||
		len(eventType)+1+len(attr.Key) != len(p.compositeKey) ||
		p.compositeKey[len(eventType)] != '.' ||
		eventType != p.compositeKey[:len(eventType)] ||
		attr.Key != p.compositeKey[len(eventType)+1:] {
		return false
	}
	if p.hasRange {
		return p.rangeMatch.MatchWithTrimmedNumbers(attr.Value)
	}
	switch p.op {
	case query.OpEqual:
		return attr.Value == p.operand
	case query.OpContains:
		return bytes.Contains([]byte(attr.Value), p.operandBytes)
	case query.OpExists:
		return true
	default:
		return false
	}
}

// predicateTracker tracks which predicates have been satisfied without heap
// allocations for queries up to 128 predicates.
type predicateTracker struct {
	total    int
	matched  int
	inline   [2]uint64
	overflow []uint64
}

func newPredicateTracker(total int) predicateTracker {
	t := predicateTracker{total: total}
	if words := (total + 63) / 64; words > len(t.inline) {
		t.overflow = make([]uint64, words-len(t.inline))
	}
	return t
}

func (t *predicateTracker) reset() {
	t.matched = 0
	t.inline = [2]uint64{}
	clear(t.overflow)
}

func (t *predicateTracker) isSet(i int) bool {
	word := i / 64
	bit := uint64(1) << (uint(i) % 64)
	if word < len(t.inline) {
		return t.inline[word]&bit != 0
	}
	return t.overflow[word-len(t.inline)]&bit != 0
}

func (t *predicateTracker) set(i int) {
	word := i / 64
	bit := uint64(1) << (uint(i) % 64)
	if word < len(t.inline) {
		if t.inline[word]&bit == 0 {
			t.inline[word] |= bit
			t.matched++
		}
		return
	}
	idx := word - len(t.inline)
	if t.overflow[idx]&bit == 0 {
		t.overflow[idx] |= bit
		t.matched++
	}
}

func (t *predicateTracker) allMatched() bool {
	return t.matched == t.total
}

// matchStoredReceipt reads a stored TxResult once and checks its position and
// (when predicates are non-empty) its indexed event attributes directly from
// the protobuf wire bytes without unmarshaling the transaction or events.
func (txi *TxIndex) matchStoredReceipt(
	match eventMatch,
	predicates []attrPredicate,
	byTransaction bool,
) (bool, error) {
	if len(match.hash) == 0 {
		return false, txindex.ErrorEmptyHash
	}
	raw, err := txi.store.Get([]byte(match.hash))
	if err != nil {
		panic(err)
	}
	if raw == nil {
		return false, nil
	}
	return rawTxResultMatches(raw, match.height, match.index, predicates, byTransaction)
}

func rawTxResultMatches(
	raw []byte,
	wantHeight int64,
	wantIndex uint32,
	predicates []attrPredicate,
	byTransaction bool,
) (bool, error) {
	var (
		height        int64
		index         uint32
		inlineResults [1][]byte
		results       = inlineResults[:0]
	)
	checkEvents := len(predicates) > 0

	for len(raw) > 0 {
		field, wireType, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return false, fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		raw = raw[n:]
		switch {
		case field == 1 && wireType == protowire.VarintType:
			var v uint64
			v, n = protowire.ConsumeVarint(raw)
			if n >= 0 {
				height = int64(v)
			}
		case field == 2 && wireType == protowire.VarintType:
			var v uint64
			v, n = protowire.ConsumeVarint(raw)
			if n >= 0 {
				index = uint32(v)
			}
		case checkEvents && field == 4 && wireType == protowire.BytesType:
			var resBytes []byte
			resBytes, n = protowire.ConsumeBytes(raw)
			if n >= 0 {
				results = append(results, resBytes)
			}
		default:
			n = protowire.ConsumeFieldValue(field, wireType, raw)
		}
		if n < 0 {
			return false, fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		raw = raw[n:]
	}

	if height != wantHeight || index != wantIndex {
		return false, nil
	}
	if !checkEvents {
		return true, nil
	}
	return rawExecResultsMatch(results, predicates, byTransaction)
}

func rawExecResultsMatch(results [][]byte, predicates []attrPredicate, byTransaction bool) (bool, error) {
	tracker := newPredicateTracker(len(predicates))
	for _, resBytes := range results {
		for len(resBytes) > 0 {
			field, wireType, n := protowire.ConsumeTag(resBytes)
			if n < 0 {
				return false, fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
			}
			resBytes = resBytes[n:]
			if field == 7 && wireType == protowire.BytesType {
				eventBytes, m := protowire.ConsumeBytes(resBytes)
				if m < 0 {
					return false, fmt.Errorf("error reading TxResult: %v", protowire.ParseError(m))
				}
				resBytes = resBytes[m:]
				if !byTransaction {
					tracker.reset()
				}
				if err := scanRawEvent(eventBytes, predicates, &tracker); err != nil {
					return false, err
				}
				if tracker.allMatched() {
					return true, nil
				}
				continue
			}
			n = protowire.ConsumeFieldValue(field, wireType, resBytes)
			if n < 0 {
				return false, fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
			}
			resBytes = resBytes[n:]
		}
	}
	return false, nil
}

func scanRawEvent(eventBytes []byte, predicates []attrPredicate, tracker *predicateTracker) error {
	var eventType []byte
	var hasAttrs bool
	b := eventBytes
	for len(b) > 0 {
		field, wireType, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		b = b[n:]
		switch {
		case field == 1 && wireType == protowire.BytesType:
			eventType, n = protowire.ConsumeBytes(b)
		case field == 2 && wireType == protowire.BytesType:
			hasAttrs = true
			n = protowire.ConsumeFieldValue(field, wireType, b)
		default:
			n = protowire.ConsumeFieldValue(field, wireType, b)
		}
		if n < 0 {
			return fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		b = b[n:]
	}
	if len(eventType) == 0 || !hasAttrs {
		return nil
	}

	anyCandidate := false
	for i := range predicates {
		if !tracker.isSet(i) && predicates[i].eventTypeMatches(eventType) {
			anyCandidate = true
			break
		}
	}
	if !anyCandidate {
		return nil
	}

	b = eventBytes
	for len(b) > 0 {
		field, wireType, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		b = b[n:]
		if field == 2 && wireType == protowire.BytesType {
			attrBytes, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return fmt.Errorf("error reading TxResult: %v", protowire.ParseError(m))
			}
			b = b[m:]
			key, val, indexed, err := parseRawAttribute(attrBytes)
			if err != nil {
				return err
			}
			if !indexed || len(key) == 0 {
				continue
			}
			for i := range predicates {
				if !tracker.isSet(i) && predicates[i].matchesRaw(eventType, key, val) {
					tracker.set(i)
					if tracker.allMatched() {
						return nil
					}
				}
			}
			continue
		}
		n = protowire.ConsumeFieldValue(field, wireType, b)
		if n < 0 {
			return fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		b = b[n:]
	}
	return nil
}

func parseRawAttribute(attrBytes []byte) (key, val []byte, indexed bool, err error) {
	for len(attrBytes) > 0 {
		field, wireType, n := protowire.ConsumeTag(attrBytes)
		if n < 0 {
			return nil, nil, false, fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		attrBytes = attrBytes[n:]
		switch {
		case field == 1 && wireType == protowire.BytesType:
			key, n = protowire.ConsumeBytes(attrBytes)
		case field == 2 && wireType == protowire.BytesType:
			val, n = protowire.ConsumeBytes(attrBytes)
		case field == 3 && wireType == protowire.VarintType:
			var v uint64
			v, n = protowire.ConsumeVarint(attrBytes)
			if n >= 0 {
				indexed = v != 0
			}
		default:
			n = protowire.ConsumeFieldValue(field, wireType, attrBytes)
		}
		if n < 0 {
			return nil, nil, false, fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		attrBytes = attrBytes[n:]
	}
	return key, val, indexed, nil
}

// receiptEventsMatch checks predicates against an already-decoded receipt's
// events (used when tx.hash already loaded the single candidate receipt).
func receiptEventsMatch(events []abci.Event, predicates []attrPredicate, byTransaction bool) bool {
	tracker := newPredicateTracker(len(predicates))
	for _, event := range events {
		if len(event.Type) == 0 {
			continue
		}
		if !byTransaction {
			tracker.reset()
		}
		for _, attr := range event.Attributes {
			if !attr.Index || len(attr.Key) == 0 {
				continue
			}
			for i := range predicates {
				if !tracker.isSet(i) && predicates[i].matchesAttr(event.Type, attr) {
					tracker.set(i)
					if tracker.allMatched() {
						return true
					}
				}
			}
		}
	}
	return false
}
