//go:build wasmbench

package wasmbench

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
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

// InterleavedPadding follows the W1 callback trace's CW-storage key shapes.
// Book entries use active lanes at prices just outside W1's bounded scans.
type InterleavedPadding struct {
	perp, vault, oracle prefix.Store
	window              uint64
}

func NewInterleavedPadding(store sdk.KVStore, perp, vault, oracle sdk.AccAddress, window uint64) InterleavedPadding {
	return InterleavedPadding{
		perp:   prefix.NewStore(store, wasmtypes.GetContractStorePrefix(perp)),
		vault:  prefix.NewStore(store, wasmtypes.GetContractStorePrefix(vault)),
		oracle: prefix.NewStore(store, wasmtypes.GetContractStorePrefix(oracle)),
		window: window,
	}
}

func cwKey(namespace string, tail ...[]byte) []byte {
	key := binary.BigEndian.AppendUint16(nil, uint16(len(namespace)))
	key = append(key, namespace...)
	for _, field := range tail {
		key = append(key, field...)
	}
	return key
}

const paddingIndex = uint64(1) << 63

var paddingUserMarker = []byte("e7id")

func (p InterleavedPadding) Set(i int) {
	// Match the fixture's account width while distributing synthetic users
	// around the real trader's keys. The final bytes identify synthetic users.
	id := binary.BigEndian.AppendUint64(nil, uint64(i))
	digest := sha256.Sum256(id)
	user := digest[:20]
	copy(user[16:], paddingUserMarker)
	addr := sdk.AccAddress(user).String()
	userKey := binary.BigEndian.AppendUint16(nil, uint16(len(addr)))
	userKey = append(userKey, addr...)
	tradeKey := binary.BigEndian.AppendUint64(userKey, paddingIndex|uint64(i))
	slot := i % 16
	market := uint16((i / 16) % 48)
	marketKey := binary.BigEndian.AppendUint16(nil, market)
	switch {
	case slot == 0 && i/16 < 512:
		token := binary.BigEndian.AppendUint16(nil, uint16(256+i/16))
		p.oracle.Set(cwKey("prices", token), fmt.Appendf(nil,
			`{"last_update_time":1767225601,"price":"%d.101238","last_oracle_address":"%s","source_timestamp_ms":1767225601000,"valid_until":1767226601}`, i+1, addr))
	case slot == 1:
		p.vault.Set(cwKey("withdraw_requests", tradeKey), fmt.Appendf(nil,
			`{"shares":"%d","assets":"%d","request_epoch":4,"claimable_epoch":7}`, 100_000+i, 99_000+i))
	case slot == 2:
		// Two-byte tuple lengths for duration and market, then window ID.
		windowKey := binary.BigEndian.AppendUint16(nil, 8)
		windowKey = binary.BigEndian.AppendUint64(windowKey, 7200)
		windowKey = binary.BigEndian.AppendUint16(windowKey, 2)
		windowKey = append(windowKey, marketKey...)
		windowKey = binary.BigEndian.AppendUint64(windowKey, p.window-1-uint64(i/(16*48)))
		p.perp.Set(cwKey("windows", windowKey), fmt.Appendf(nil, `{"oi_long_usd":"%d","oi_short_usd":"0"}`, 8_000_000_000+i))
	case slot == 3:
		p.perp.Set(cwKey("trader_infos", []byte(addr)), fmt.Appendf(nil,
			`{"last_ts_updated":1767225601,"trailing_points":"%d"}`, 500_000_000+i))
	case slot < 8 && slot >= 4:
		// W1 trades are long limits. At mark 100 their descending lane
		// stops at rank MaxUint128 - 100e18, inclusive. One atom less
		// in price increases rank by one, outside the sweep.
		book := binary.BigEndian.AppendUint16(nil, 4)
		book = binary.BigEndian.AppendUint32(book, uint32(market)*4+2)
		book = binary.BigEndian.AppendUint16(book, 16)
		book = binary.BigEndian.AppendUint64(book, 0xfffffffffffffffa)
		book = binary.BigEndian.AppendUint64(book, 0x9438a1d29cefffff+1+uint64(i))
		p.perp.Set(cwKey("cond/v2/book", book, tradeKey), []byte("null"))
	case slot < 11 && slot >= 8:
		p.perp.Set(cwKey("trade_infos", tradeKey), fmt.Appendf(nil,
			`{"created_block":1,"closed_block":2,"closed_price":"100","max_slippage_p":"0.005","collateral_price_usd":"1","position_size_usd":"%d","last_update_block":2}`, 500_000_000+i))
	default:
		p.perp.Set(cwKey("trades", tradeKey), fmt.Appendf(nil,
			`{"user":"%s","market_index":"MarketIndex(%d)","index":"UserTradeIndex(%d)","leverage":"5","long":true,"is_open":false,"trade_type":"trade","collateral_index":"TokenIndex(1)","collateral_amount":"%d","open_price":"100","tp":null,"sl":null,"is_evm_origin":false,"initial_position_size_usd":"%d","closed_price":"100","created_block":1,"closed_block":2}`, addr, market, i, 100_000_000+i, 500_000_000+i))
	}
}

// IsInterleavedPadding recognizes only the shapes emitted above for the Perp
// and Vault hashes. Oracle padding uses token IDs outside the fixture.
func IsInterleavedPadding(key []byte, window uint64) bool {
	if len(key) < 2 {
		return false
	}
	n := int(binary.BigEndian.Uint16(key))
	if len(key) < 2+n {
		return false
	}
	name, tail := string(key[2:2+n]), key[2+n:]
	switch name {
	case "trades", "trade_infos", "cond/v2/book", "withdraw_requests":
		return len(tail) >= 8 && binary.BigEndian.Uint64(tail[len(tail)-8:])&paddingIndex != 0
	case "trader_infos":
		addr, err := sdk.AccAddressFromBech32(string(tail))
		return err == nil && bytes.HasSuffix(addr, paddingUserMarker)
	case "windows":
		return len(tail) == 22 && binary.BigEndian.Uint64(tail[14:]) < window
	default:
		return false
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
