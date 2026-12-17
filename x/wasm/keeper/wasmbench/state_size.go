//go:build wasmbench

package wasmbench

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"time"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// StatePaddingPrefix is a reserved CW-storage namespace for E7 filler keys.
const StatePaddingPrefix = "\x00\x07~wbb-e7"

// PadWasmState adds the requested range of synthetic keys to the Wasm IAVL
// store. Callers commit the batches before reopening the fixture.
func PadWasmState(store sdk.KVStore, perp sdk.AccAddress, start, end int) {
	const unrelated = 16
	var stores [unrelated + 1]prefix.Store
	stores[0] = prefix.NewStore(store, wasmtypes.GetContractStorePrefix(perp))
	for i := range unrelated {
		addr := sha256.Sum256([]byte{byte(i)})
		stores[i+1] = prefix.NewStore(store, wasmtypes.GetContractStorePrefix(addr[:]))
	}

	for i := start; i < end; i++ {
		// Most keys belong to Perp. Spread the rest among disjoint contracts.
		bucket := 0
		if i%32 == 0 {
			bucket = 1 + (i/32)%unrelated
		}
		key := make([]byte, 56)
		copy(key, StatePaddingPrefix)
		id := key[len(StatePaddingPrefix) : len(StatePaddingPrefix)+8]
		binary.BigEndian.PutUint64(id, uint64(i))
		digest := sha256.Sum256(id)
		copy(key[len(StatePaddingPrefix)+8:], digest[:])
		value := make([]byte, 0, 320)
		value = append(value, `{"trader":"nibi1`...)
		value = hex.AppendEncode(value, digest[:])
		value = append(value, `","market_index":17,"leverage":"2","long":true,"is_open":true,"collateral_amount":"100000000","open_price":"110.13","take_profit":"116.24","stop_loss":"101.18","trade_hash":"`...)
		value = hex.AppendEncode(value, digest[:])
		value = append(value, `"}`...)
		stores[bucket].Set(key, value)
	}
}

// StoreTime measures synchronous Go store work inside Wasm callbacks.
type StoreTime time.Duration

func (elapsed *StoreTime) Before(_ Call, callbacks Callbacks) (Callbacks, func(any, uint64, error)) {
	callbacks.Store = timedStore{KVStore: callbacks.Store, elapsed: elapsed}
	return callbacks, nil
}

type timedStore struct {
	wvm.KVStore
	elapsed *StoreTime
}

func (s timedStore) Get(key []byte) []byte {
	start := time.Now()
	value := s.KVStore.Get(key)
	*s.elapsed += StoreTime(time.Since(start))
	return value
}

func (s timedStore) Set(key, value []byte) {
	start := time.Now()
	s.KVStore.Set(key, value)
	*s.elapsed += StoreTime(time.Since(start))
}

func (s timedStore) Delete(key []byte) {
	start := time.Now()
	s.KVStore.Delete(key)
	*s.elapsed += StoreTime(time.Since(start))
}

func (s timedStore) Iterator(start, end []byte) wvm.Iterator {
	before := time.Now()
	it := s.KVStore.Iterator(start, end)
	*s.elapsed += StoreTime(time.Since(before))
	return timedIterator{Iterator: it, elapsed: s.elapsed}
}

func (s timedStore) ReverseIterator(start, end []byte) wvm.Iterator {
	before := time.Now()
	it := s.KVStore.ReverseIterator(start, end)
	*s.elapsed += StoreTime(time.Since(before))
	return timedIterator{Iterator: it, elapsed: s.elapsed}
}

type timedIterator struct {
	wvm.Iterator
	elapsed *StoreTime
}

func (it timedIterator) Valid() bool {
	start := time.Now()
	valid := it.Iterator.Valid()
	*it.elapsed += StoreTime(time.Since(start))
	return valid
}

func (it timedIterator) Next() {
	start := time.Now()
	it.Iterator.Next()
	*it.elapsed += StoreTime(time.Since(start))
}

func (it timedIterator) Key() []byte {
	start := time.Now()
	key := it.Iterator.Key()
	*it.elapsed += StoreTime(time.Since(start))
	return key
}

func (it timedIterator) Value() []byte {
	start := time.Now()
	value := it.Iterator.Value()
	*it.elapsed += StoreTime(time.Since(start))
	return value
}

func (it timedIterator) Error() error {
	start := time.Now()
	err := it.Iterator.Error()
	*it.elapsed += StoreTime(time.Since(start))
	return err
}

func (it timedIterator) Close() error {
	start := time.Now()
	err := it.Iterator.Close()
	*it.elapsed += StoreTime(time.Since(start))
	return err
}
