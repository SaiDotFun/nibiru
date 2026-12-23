package difftest

import (
	"bytes"
	"fmt"
	"math/rand"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// CheckStore compares every read of a store with the expected records: point
// reads of all keys, full scans, and scans over random bounds both ways.
func CheckStore(store types.KVStore, want map[string][]byte, keys [][]byte, rng *rand.Rand) error {
	for _, key := range keys {
		value, present := want[string(key)]
		got := store.Get(key)
		if store.Has(key) != present || (got != nil) != present || !bytes.Equal(got, value) {
			return fmt.Errorf("get %x: got %s, want %s (present %t, has %t)",
				key, short(got), short(value), present, store.Has(key))
		}
	}
	if err := checkRange(store, want, nil, nil); err != nil {
		return err
	}
	for i := 0; i < 4; i++ {
		if err := checkRange(store, want, randomBound(rng, keys), randomBound(rng, keys)); err != nil {
			return err
		}
	}
	return nil
}

// checkRange scans [start, end) forward and in reverse.
func checkRange(store types.KVStore, want map[string][]byte, start, end []byte) error {
	if start != nil && end != nil && bytes.Compare(start, end) > 0 {
		start, end = end, start
	}
	var expected [][]byte
	for _, key := range sortedKeys(want) {
		if bytes.Compare(key, start) >= 0 && (end == nil || bytes.Compare(key, end) < 0) {
			expected = append(expected, key)
		}
	}
	if err := checkScan(store.Iterator(start, end), want, expected); err != nil {
		return fmt.Errorf("iterator [%x, %x): %w", start, end, err)
	}
	for i, j := 0, len(expected)-1; i < j; i, j = i+1, j-1 {
		expected[i], expected[j] = expected[j], expected[i]
	}
	if err := checkScan(store.ReverseIterator(start, end), want, expected); err != nil {
		return fmt.Errorf("reverse iterator [%x, %x): %w", start, end, err)
	}
	return nil
}

func checkScan(it types.Iterator, want map[string][]byte, expected [][]byte) (err error) {
	defer func() {
		if closeErr := it.Close(); err == nil {
			err = closeErr
		}
	}()
	for i, key := range expected {
		if !it.Valid() {
			return fmt.Errorf("ended after %d of %d records: %v", i, len(expected), it.Error())
		}
		if !bytes.Equal(it.Key(), key) || !bytes.Equal(it.Value(), want[string(key)]) {
			return fmt.Errorf("record %d: got %x=%s, want %x=%s",
				i, it.Key(), short(it.Value()), key, short(want[string(key)]))
		}
		it.Next()
	}
	if it.Valid() {
		return fmt.Errorf("extra record %x after %d", it.Key(), len(expected))
	}
	return nil // an exhausted cachekv iterator reports an error by design
}

// randomBound returns nil, an existing key, or a key's immediate successor.
func randomBound(rng *rand.Rand, keys [][]byte) []byte {
	if len(keys) == 0 || rng.Intn(5) == 0 {
		return nil
	}
	key := append([]byte{}, keys[rng.Intn(len(keys))]...)
	if rng.Intn(2) == 0 {
		key = append(key, 0)
	}
	return key
}

func short(b []byte) string {
	if len(b) > 16 {
		return fmt.Sprintf("%x...(%d bytes)", b[:16], len(b))
	}
	return fmt.Sprintf("%x", b)
}
