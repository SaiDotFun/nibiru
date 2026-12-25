// Package flat defines the shared types of the flat application store.
//
// The flat store keeps one live record per (store, key) on Pebble, a reverse
// delta per changed key, and one LtHash summary per persistent store. It is an
// alternative to rootmulti and is never selected by default. Subpackages
// implement the parts and depend on this package, not on each other's
// internals.
package flat

import (
	"encoding/binary"
	"errors"
)

// Record namespaces: the first byte of every physical key.
const (
	NSLive    byte = 0x01 // NSLive | store | key -> value
	NSHistory byte = 0x02 // NSHistory | store | key | height -> prior state
	NSChanged byte = 0x03 // NSChanged | height | store | key -> empty, for pruning
	NSSummary byte = 0x04 // NSSummary | store -> 2048-byte LtHash summary
	NSMeta    byte = 0x05 // NSMeta | name -> commit info, coverage, activation marker
)

var (
	// ErrPruned means the height is older than the verified coverage.
	ErrPruned = errors.New("flat: height is outside retained history")
	// ErrFutureHeight means the height is above the committed tip.
	ErrFutureHeight = errors.New("flat: height is above the committed tip")
	// ErrCorrupt means a record or summary failed validation.
	ErrCorrupt = errors.New("flat: corrupt record")
)

// Value is a record state. A nil *Value is never used: absence is
// Present=false, and a present empty value is Present=true with len 0.
type Value struct {
	Present bool
	Bytes   []byte
}

// Change is one key's net change across a whole block. Old is the committed
// state before the block and New the state after it. Old equals New never
// appears in a Delta.
type Change struct {
	Key []byte
	Old Value
	New Value
}

// StoreDelta holds one store's changes in ascending key order without
// duplicate keys.
type StoreDelta struct {
	Store   string
	Changes []Change
}

// Delta is a block's net change, with stores in ascending name order.
type Delta struct {
	Height int64
	Stores []StoreDelta
}

// Reader serves point reads and ordered scans at one pinned height.
// Iterator bounds are [start, end); nil means unbounded.
type Reader interface {
	Height() int64
	Get(store string, key []byte) (Value, error)
	Iterator(store string, start, end []byte, reverse bool) (Iterator, error)
	Close() error
}

// Iterator walks live records of one store at the Reader's height. Key and
// Value are valid until the next call to Next or Close.
type Iterator interface {
	Valid() bool
	Next()
	Key() []byte
	Value() []byte
	Error() error
	Close() error
}

// AppendEscaped appends an order-preserving, self-delimiting encoding of b:
// 0x00 becomes 0x00 0xFF, and 0x00 0x01 terminates. Every variable-length
// component before the last one in a physical key uses it.
func AppendEscaped(dst, b []byte) []byte {
	for _, c := range b {
		dst = append(dst, c)
		if c == 0 {
			dst = append(dst, 0xFF)
		}
	}
	return append(dst, 0x00, 0x01)
}

// CutEscaped decodes one AppendEscaped component and returns the remainder.
func CutEscaped(src []byte) (component, rest []byte, err error) {
	for i := 0; i < len(src); i++ {
		if src[i] != 0 {
			component = append(component, src[i])
			continue
		}
		if i+1 >= len(src) {
			return nil, nil, ErrCorrupt
		}
		switch src[i+1] {
		case 0xFF:
			component = append(component, 0)
			i++
		case 0x01:
			return component, src[i+2:], nil
		default:
			return nil, nil, ErrCorrupt
		}
	}
	return nil, nil, ErrCorrupt
}

// LiveKey is NSLive | escaped(store) | key.
func LiveKey(store string, key []byte) []byte {
	out := AppendEscaped([]byte{NSLive}, []byte(store))
	return append(out, key...)
}

// HistoryKey is NSHistory | escaped(store) | escaped(key) | height (uint64 BE).
func HistoryKey(store string, key []byte, height int64) []byte {
	out := AppendEscaped([]byte{NSHistory}, []byte(store))
	out = AppendEscaped(out, key)
	return binary.BigEndian.AppendUint64(out, uint64(height))
}

// ChangedKey is NSChanged | height (uint64 BE) | escaped(store) | key.
func ChangedKey(height int64, store string, key []byte) []byte {
	out := binary.BigEndian.AppendUint64([]byte{NSChanged}, uint64(height))
	out = AppendEscaped(out, []byte(store))
	return append(out, key...)
}

// SummaryKey is NSSummary | store.
func SummaryKey(store string) []byte { return append([]byte{NSSummary}, store...) }

// MetaKey is NSMeta | name.
func MetaKey(name string) []byte { return append([]byte{NSMeta}, name...) }

// EncodeValue encodes a prior state: 0x00 for absent, 0x01 | bytes for present.
func EncodeValue(v Value) []byte {
	if !v.Present {
		return []byte{0}
	}
	return append([]byte{1}, v.Bytes...)
}

// DecodeValue is the inverse of EncodeValue.
func DecodeValue(b []byte) (Value, error) {
	switch {
	case len(b) == 1 && b[0] == 0:
		return Value{}, nil
	case len(b) >= 1 && b[0] == 1:
		return Value{Present: true, Bytes: append([]byte{}, b[1:]...)}, nil
	}
	return Value{}, ErrCorrupt
}
