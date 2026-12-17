//go:build wasmbench

package api

/*
#include <string.h>
#include <time.h>
#include "bindings.h"

enum { GET, SET, DELETE, SCAN, NEXT, OP_KINDS };

typedef struct {
	size_t offset;
	int64_t len;
} ReplayBytes;

typedef struct {
	int kind;
	int order;
	uint64_t iterator;
	ReplayBytes a, b, key, value;
} ReplayOp;

static U8SliceView replay_view(const uint8_t *data, ReplayBytes span) {
	if (span.len < 0) return (U8SliceView){.is_none = true};
	return (U8SliceView){.ptr = data + span.offset, .len = span.len};
}

static bool replay_equal(UnmanagedVector output, const uint8_t *data, ReplayBytes span) {
	if (span.len < 0) return output.is_none;
	return !output.is_none && output.len == (size_t)span.len &&
		(output.len == 0 || memcmp(output.ptr, data + span.offset, output.len) == 0);
}

static uint64_t replay_ns(void) {
	struct timespec now;
	clock_gettime(CLOCK_MONOTONIC, &now);
	return (uint64_t)now.tv_sec * 1000000000 + now.tv_nsec;
}

static size_t replay_store(Db db, uint64_t call_id, Iterator_vtable iter,
		const ReplayOp *ops, size_t count, const uint8_t *data, bool verify, uint64_t *times) {
	for (size_t i = 0; i < count; ++i) {
		const ReplayOp *op = &ops[i];
		U8SliceView a = replay_view(data, op->a), b = replay_view(data, op->b);
		iterator_t ref = {.call_id = call_id, .iterator_index = op->iterator};
		UnmanagedVector key = {.is_none = true}, value = {.is_none = true}, err = {.is_none = true};
		uint64_t used = 0;
		GoIter out = {0};
		int code;
		uint64_t start = times ? replay_ns() : 0;
		switch (op->kind) {
		case GET: code = db.vtable.read_db(db.state, db.gas_meter, &used, a, &value, &err); break;
		case SET: code = db.vtable.write_db(db.state, db.gas_meter, &used, a, b, &err); break;
		case DELETE: code = db.vtable.remove_db(db.state, db.gas_meter, &used, a, &err); break;
		case SCAN: code = db.vtable.scan_db(db.state, db.gas_meter, &used, a, b, op->order, &out, &err); break;
		case NEXT: code = iter.next(ref, db.gas_meter, &used, &key, &value, &err); break;
		default: return i;
		}
		bool equal = !verify || (replay_equal(key, data, op->key) && replay_equal(value, data, op->value));
		// Rust consumes each Vec and drops it on the native side.
		if (!key.is_none) destroy_unmanaged_vector(key);
		if (!value.is_none) destroy_unmanaged_vector(value);
		if (!err.is_none) destroy_unmanaged_vector(err);
		if (times) times[op->kind] += replay_ns() - start;
		if (code != GoError_None || !equal || (op->kind == SCAN &&
			(out.state.call_id != call_id || out.state.iterator_index != op->iterator))) return i;
	}
	return count;
}
*/
import "C"

import (
	"fmt"
	"runtime"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
)

type StoreReplayKind int

const (
	ReplayGet    StoreReplayKind = C.GET
	ReplaySet    StoreReplayKind = C.SET
	ReplayDelete StoreReplayKind = C.DELETE
	ReplayScan   StoreReplayKind = C.SCAN
	ReplayNext   StoreReplayKind = C.NEXT
	ReplayKinds                  = C.OP_KINDS
)

type StoreReplayOp struct {
	Kind       StoreReplayKind
	A, B       []byte
	Key, Value []byte
	Order      int
	Iterator   uint64
}

// PreparedStoreReplay holds pointer-free input for the native driver. The arena
// starts with one byte so a present empty slice can have a non-null address.
type PreparedStoreReplay struct {
	ops  []C.ReplayOp
	data []byte
}

func PrepareStoreReplay(ops []StoreReplayOp) PreparedStoreReplay {
	p := PreparedStoreReplay{ops: make([]C.ReplayOp, len(ops)), data: []byte{0}}
	pack := func(b []byte) C.ReplayBytes {
		if b == nil {
			return C.ReplayBytes{len: -1}
		}
		span := C.ReplayBytes{offset: C.size_t(len(p.data)), len: C.int64_t(len(b))}
		p.data = append(p.data, b...)
		return span
	}
	for i, op := range ops {
		p.ops[i] = C.ReplayOp{kind: C.int(op.Kind), order: C.int(op.Order), iterator: C.uint64_t(op.Iterator),
			a: pack(op.A), b: pack(op.B), key: pack(op.Key), value: pack(op.Value)}
	}
	return p
}

// StoreReplayCall owns a real wasmvm iterator frame for one recorded call.
type StoreReplayCall struct {
	state DBState
	gas   wvm.GasMeter
}

func NewStoreReplayCall(store wvm.KVStore, gas wvm.GasMeter) *StoreReplayCall {
	return &StoreReplayCall{state: buildDBState(store, startCall()), gas: gas}
}

func (call *StoreReplayCall) Close() {
	endCall(call.state.CallID)
}

func (call *StoreReplayCall) Run(p PreparedStoreReplay, verify bool, times *[ReplayKinds]uint64) error {
	if len(p.ops) == 0 {
		return nil
	}
	var durations *C.uint64_t
	if times != nil {
		durations = (*C.uint64_t)(&times[0])
	}
	db := buildDB(&call.state, &call.gas)
	done := C.replay_store(db, C.uint64_t(call.state.CallID), iterator_vtable,
		&p.ops[0], C.size_t(len(p.ops)), (*C.uint8_t)(&p.data[0]), C.bool(verify), durations)
	runtime.KeepAlive(call)
	if int(done) != len(p.ops) {
		return fmt.Errorf("store replay callback or result mismatch at operation %d (kind %d)", done, p.ops[done].kind)
	}
	return nil
}
