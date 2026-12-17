//go:build wasmbench

package wasmbench

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"time"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/gaskv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	vm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

type StoreTrace struct {
	Key      storetypes.StoreKey
	Context  func(vm.Querier) sdk.Context
	stores   map[sdk.KVStore]int
	branches []storeBranch
	calls    []storeCall
	chunks   []storeChunk
	Counts   [vm.ReplayKinds]int
}

type storeBranch struct {
	parent int
	last   int
	dirty  bool
}

type storeCall struct {
	branch             int
	prefix             []byte
	gasConfig          storetypes.GasConfig
	bounded            bool
	gasLimit, gasStart sdk.Gas
	vmLimit            uint64
	native             vm.PreparedStoreReplay
}

type storeChunk struct {
	call  int
	ops   []vm.StoreReplayOp
	close bool
	flush []int
}

// Start records a sweep rooted at the given disposable SDK cache.
func (trace *StoreTrace) Start(ctx sdk.Context) {
	trace.stores = map[sdk.KVStore]int{ctx.MultiStore().GetKVStore(trace.Key): 0}
	trace.branches = []storeBranch{{parent: -1}}
}

func (trace *StoreTrace) branch(store sdk.KVStore) int {
	if id, ok := trace.stores[store]; ok {
		return id
	}
	cache, ok := store.(*cachekv.Store)
	if !ok {
		panic(fmt.Sprintf("store %T is not under the recorded sweep cache", store))
	}
	parent := trace.branch(cache.ReplayParent())
	id := len(trace.branches)
	trace.stores[store] = id
	trace.branches = append(trace.branches, storeBranch{parent: parent})
	return id
}

func (trace *StoreTrace) Before(call Call, callbacks Callbacks) (Callbacks, func(any, uint64, error)) {
	if trace.stores == nil {
		return callbacks, nil
	}
	ctx := trace.Context(callbacks.Querier)
	addr := sdk.MustAccAddressFromBech32(call.Env.Contract.Address)
	id := len(trace.calls)
	meter := ctx.GasMeter()
	bounded := reflect.TypeOf(meter) == reflect.TypeOf(sdk.NewGasMeter(0))
	if !bounded && reflect.TypeOf(meter) != reflect.TypeOf(sdk.NewInfiniteGasMeter()) {
		panic(fmt.Sprintf("unsupported W1 gas meter %T", meter))
	}
	trace.calls = append(trace.calls, storeCall{
		branch:    trace.branch(ctx.MultiStore().GetKVStore(trace.Key)),
		prefix:    wasmtypes.GetContractStorePrefix(addr),
		gasConfig: ctx.KVGasConfig(),
		bounded:   bounded, gasLimit: meter.Limit(), gasStart: meter.GasConsumed(),
		vmLimit: call.GasLimit,
	})
	trace.chunk(id)
	callbacks.Store = &traceStore{KVStore: callbacks.Store, trace: trace, call: id}
	return callbacks, func(_ any, _ uint64, err error) {
		if err != nil {
			panic(fmt.Sprintf("store replay expects a successful W1 call, %s: %v", call.EntryPoint, err))
		}
		trace.chunk(id).close = true
	}
}

func (trace *StoreTrace) chunk(call int) *storeChunk {
	i := len(trace.chunks) - 1
	if i < 0 || trace.chunks[i].call != call || trace.chunks[i].close {
		trace.chunks = append(trace.chunks, storeChunk{call: call})
		i++
	}
	return &trace.chunks[i]
}

func (trace *StoreTrace) Prepare() {
	trace.stores = nil
	for i := range trace.chunks {
		chunk := &trace.chunks[i]
		trace.calls[chunk.call].native.AddSpan(chunk.ops)
		written := false
		for _, op := range chunk.ops {
			written = written || op.Kind == vm.ReplaySet || op.Kind == vm.ReplayDelete
		}
		for b := trace.calls[chunk.call].branch; b > 0; b = trace.branches[b].parent {
			trace.branches[b].last = i
			trace.branches[b].dirty = trace.branches[b].dirty || written
		}
	}
	// Successful W1 submessages publish writes to their parent after the
	// last VM activity in that branch. Read-only query branches are discarded.
	for b := len(trace.branches) - 1; b > 0; b-- {
		if branch := trace.branches[b]; branch.dirty {
			chunk := &trace.chunks[branch.last]
			chunk.flush = append(chunk.flush, b)
		}
	}
}

// WriteTrace saves the inputs, expected outputs, and VM call boundaries in order.
func (trace *StoreTrace) WriteTrace(w io.Writer) error {
	encoder := json.NewEncoder(w)
	for _, chunk := range trace.chunks {
		call := trace.calls[chunk.call]
		var ancestors []int
		for b := call.branch; b >= 0; b = trace.branches[b].parent {
			ancestors = append(ancestors, b)
		}
		err := encoder.Encode(struct {
			Call      int                `json:"call"`
			Prefix    []byte             `json:"prefix"`
			CachePath []int              `json:"cache_leaf_to_root"`
			Bounded   bool               `json:"bounded_meter"`
			GasLimit  uint64             `json:"sdk_gas_limit"`
			GasStart  uint64             `json:"sdk_gas_start"`
			VMLimit   uint64             `json:"vm_gas_limit"`
			Ops       []vm.StoreReplayOp `json:"ops"`
			Close     bool               `json:"close"`
			Flush     []int              `json:"flush"`
		}{
			Call: chunk.call, Prefix: call.prefix, CachePath: ancestors,
			Bounded: call.bounded, GasLimit: call.gasLimit, GasStart: call.gasStart, VMLimit: call.vmLimit,
			Ops: chunk.ops, Close: chunk.close, Flush: chunk.flush,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

type traceStore struct {
	vm.KVStore
	trace     *StoreTrace
	call      int
	iterators uint64
}

func (s *traceStore) add(op vm.StoreReplayOp) {
	op.A, op.B = bytes.Clone(op.A), bytes.Clone(op.B)
	op.Key, op.Value = bytes.Clone(op.Key), bytes.Clone(op.Value)
	chunk := s.trace.chunk(s.call)
	chunk.ops = append(chunk.ops, op)
	s.trace.Counts[op.Kind]++
}

func (s *traceStore) Get(key []byte) []byte {
	value := s.KVStore.Get(key)
	s.add(vm.StoreReplayOp{Kind: vm.ReplayGet, A: key, Value: value})
	return value
}

func (s *traceStore) Set(key, value []byte) {
	s.KVStore.Set(key, value)
	s.add(vm.StoreReplayOp{Kind: vm.ReplaySet, A: key, B: value})
}

func (s *traceStore) Delete(key []byte) {
	s.KVStore.Delete(key)
	s.add(vm.StoreReplayOp{Kind: vm.ReplayDelete, A: key})
}

func (s *traceStore) Iterator(start, end []byte) wvm.Iterator {
	return s.scan(s.KVStore.Iterator(start, end), start, end, 1)
}

func (s *traceStore) ReverseIterator(start, end []byte) wvm.Iterator {
	return s.scan(s.KVStore.ReverseIterator(start, end), start, end, 2)
}

func (s *traceStore) scan(it wvm.Iterator, start, end []byte, order int) wvm.Iterator {
	s.iterators++
	s.add(vm.StoreReplayOp{Kind: vm.ReplayScan, A: start, B: end, Order: order, Iterator: s.iterators})
	return &traceIterator{Iterator: it, store: s, id: s.iterators}
}

type traceIterator struct {
	wvm.Iterator
	store      *traceStore
	id         uint64
	key, value []byte
}

func (it *traceIterator) Valid() bool {
	valid := it.Iterator.Valid()
	if !valid {
		it.store.add(vm.StoreReplayOp{Kind: vm.ReplayNext, Iterator: it.id})
	}
	return valid
}

func (it *traceIterator) Key() []byte {
	it.key = it.Iterator.Key()
	return it.key
}

func (it *traceIterator) Value() []byte {
	it.value = it.Iterator.Value()
	return it.value
}

func (it *traceIterator) Next() {
	if it.key == nil || it.value == nil {
		panic("W1 replay requires paired iterator keys and values")
	}
	it.Iterator.Next()
	it.store.add(vm.StoreReplayOp{Kind: vm.ReplayNext, Iterator: it.id, Key: it.key, Value: it.value})
	it.key, it.value = nil, nil
}

// ReplayTiming sums callback spans. Cache publication between spans is keeper
// work and happens outside the timer.
type ReplayTiming struct {
	Wall time.Duration
	Ops  [vm.ReplayKinds]uint64
}

type directReplayCall struct {
	store     vm.KVStore
	iterators []wvm.Iterator
}

func (call *directReplayCall) run(ops []vm.StoreReplayOp, verify bool, times *[vm.ReplayKinds]uint64) error {
	for i, op := range ops {
		var start time.Time
		if times != nil {
			start = time.Now()
		}
		var key, value []byte
		switch op.Kind {
		case vm.ReplayGet:
			value = call.store.Get(op.A)
		case vm.ReplaySet:
			call.store.Set(op.A, op.B)
		case vm.ReplayDelete:
			call.store.Delete(op.A)
		case vm.ReplayScan:
			var it wvm.Iterator
			if op.Order == 1 {
				it = call.store.Iterator(op.A, op.B)
			} else {
				it = call.store.ReverseIterator(op.A, op.B)
			}
			call.iterators = append(call.iterators, it)
		case vm.ReplayNext:
			it := call.iterators[op.Iterator-1]
			if it.Valid() {
				key, value = it.Key(), it.Value()
				it.Next()
			}
		}
		if times != nil {
			times[op.Kind] += uint64(time.Since(start))
		}
		if verify && (!sameBytes(key, op.Key) || !sameBytes(value, op.Value)) {
			return fmt.Errorf("direct result mismatch at operation %d (kind %d, key %q, want %q)", i, op.Kind, key, op.Key)
		}
	}
	return nil
}

func sameBytes(a, b []byte) bool {
	return (a == nil) == (b == nil) && bytes.Equal(a, b)
}

func (trace *StoreTrace) Replay(root sdk.KVStore, gas func(sdk.GasMeter) vm.GasMeter, native, verify, perOp bool) (ReplayTiming, error) {
	stores := make([]sdk.KVStore, len(trace.branches))
	stores[0] = root
	for b := 1; b < len(stores); b++ {
		stores[b] = cachekv.NewStore(stores[trace.branches[b].parent])
	}
	calls := make([]directReplayCall, len(trace.calls))
	meters := make([]sdk.GasMeter, len(trace.calls))
	for i, definition := range trace.calls {
		meter := sdk.NewInfiniteGasMeter()
		if definition.bounded {
			meter = sdk.NewGasMeter(definition.gasLimit)
		}
		meter.ConsumeGas(definition.gasStart, "gas before recorded VM entry")
		meters[i] = meter
		store := gaskv.NewStore(stores[definition.branch], meter, definition.gasConfig)
		calls[i].store = wasmtypes.NewStoreAdapter(prefix.NewStore(store, definition.prefix))
	}
	var sample ReplayTiming
	var times *[vm.ReplayKinds]uint64
	if perOp {
		times = &sample.Ops
	}
	publish := func(chunk storeChunk) {
		for _, b := range chunk.flush {
			stores[b].(*cachekv.Store).Write()
		}
	}
	if native {
		var cursor int
		var run func() error
		run = func() error {
			id := trace.chunks[cursor].call
			definition := trace.calls[id]
			meter := gas(meters[id])
			before := meter.GasConsumed()
			var nestedErr error
			ns, used, err := vm.ReplayStoreCall(calls[id].store, meter, definition.vmLimit, definition.native, verify, times, func() bool {
				publish(trace.chunks[cursor])
				cursor++
				for cursor < len(trace.chunks) && trace.chunks[cursor].call != id {
					if nestedErr = run(); nestedErr != nil {
						return false
					}
				}
				return cursor < len(trace.chunks)
			})
			if nestedErr != nil {
				return nestedErr
			}
			if err != nil {
				return fmt.Errorf("VM call %d, span %d: %w", id, cursor, err)
			}
			if cursor >= len(trace.chunks) || trace.chunks[cursor].call != id || !trace.chunks[cursor].close {
				return fmt.Errorf("VM call %d did not reach its recorded close", id)
			}
			if verify && used != meter.GasConsumed()-before {
				return fmt.Errorf("VM call %d callback gas %d differs from charged gas %d", id, used, meter.GasConsumed()-before)
			}
			sample.Wall += time.Duration(ns)
			publish(trace.chunks[cursor])
			cursor++
			return nil
		}
		for cursor < len(trace.chunks) {
			if err := run(); err != nil {
				return sample, err
			}
		}
		return sample, nil
	}

	for i, chunk := range trace.chunks {
		call := &calls[chunk.call]
		start := time.Now()
		err := call.run(chunk.ops, verify, times)
		sample.Wall += time.Since(start)
		if chunk.close {
			for _, it := range call.iterators {
				_ = it.Close()
			}
			call.iterators = nil
		}
		if err != nil {
			for _, open := range calls {
				for _, it := range open.iterators {
					_ = it.Close()
				}
			}
			return sample, fmt.Errorf("call %d span %d: %w", chunk.call, i, err)
		}
		publish(chunk)
	}
	return sample, nil
}
