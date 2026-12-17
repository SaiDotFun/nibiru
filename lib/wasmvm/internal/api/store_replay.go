//go:build wasmbench

package api

/*
#include <dlfcn.h>
#include "bindings.h"

enum { GET, SET, DELETE, SCAN, NEXT, OP_KINDS };

typedef struct {
	size_t offset;
	int64_t len;
} ReplayBytes;

typedef struct {
	int kind, order;
	uint64_t iterator;
	ReplayBytes a, b, key, value;
} ReplayOp;

typedef struct {
	uint64_t wall_ns, gas_used, ops_ns[OP_KINDS];
} ReplayTiming;

extern bool e2Resume(uintptr_t token);

typedef size_t (*replay_driver)(Db, const ReplayOp *, size_t, const size_t *, size_t,
	const uint8_t *, size_t, bool, bool, uint64_t, uintptr_t, bool (*)(uintptr_t), ReplayTiming *);

static bool e2_available(void) {
	return dlsym(RTLD_DEFAULT, "e2_replay_store") != NULL;
}

static size_t e2_run(Db db, const ReplayOp *ops, size_t count, const size_t *ends, size_t spans,
		const uint8_t *data, size_t data_len, bool verify, bool per_op, uint64_t gas_limit,
		uintptr_t token, ReplayTiming *timing) {
	replay_driver run = (replay_driver)dlsym(RTLD_DEFAULT, "e2_replay_store");
	return run ? run(db, ops, count, ends, spans, data, data_len, verify, per_op,
		gas_limit, token, e2Resume, timing) : count + 2;
}
*/
import "C"

import (
	"fmt"
	"runtime"
	"runtime/cgo"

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

// PreparedStoreReplay is pointer-free input for one native invocation.
type PreparedStoreReplay struct {
	ops  []C.ReplayOp
	ends []C.size_t
	data []byte
}

func (p *PreparedStoreReplay) AddSpan(ops []StoreReplayOp) {
	if len(p.data) == 0 {
		p.data = []byte{0}
	}
	pack := func(b []byte) C.ReplayBytes {
		if b == nil {
			return C.ReplayBytes{len: -1}
		}
		span := C.ReplayBytes{offset: C.size_t(len(p.data)), len: C.int64_t(len(b))}
		p.data = append(p.data, b...)
		return span
	}
	for _, op := range ops {
		p.ops = append(p.ops, C.ReplayOp{
			kind: C.int(op.Kind), order: C.int(op.Order), iterator: C.uint64_t(op.Iterator),
			a: pack(op.A), b: pack(op.B), key: pack(op.Key), value: pack(op.Value),
		})
	}
	p.ends = append(p.ends, C.size_t(len(p.ops)))
}

func StoreReplayAvailable() bool {
	return bool(C.e2_available())
}

//export e2Resume
func e2Resume(token C.uintptr_t) C.bool {
	return C.bool(cgo.Handle(token).Value().(func() bool)())
}

// ReplayStoreCall gives every recorded VM call one outer cgo entry. The Rust
// span clock excludes the continuation, including its nested calls.
func ReplayStoreCall(store wvm.KVStore, gas wvm.GasMeter, limit uint64, p PreparedStoreReplay,
	verify bool, times *[ReplayKinds]uint64, resume func() bool,
) (wallNS, gasUsed uint64, err error) {
	callID := startCall()
	defer endCall(callID)
	state := buildDBState(store, callID)
	db := buildDB(&state, &gas)

	// Rust requires a valid pointer even for a zero-length slice.
	var empty C.ReplayOp
	ops := &empty
	if len(p.ops) > 0 {
		ops = &p.ops[0]
	}
	token := cgo.NewHandle(resume)
	defer token.Delete()
	var timing C.ReplayTiming
	done := C.e2_run(db, ops, C.size_t(len(p.ops)), &p.ends[0], C.size_t(len(p.ends)),
		(*C.uint8_t)(&p.data[0]), C.size_t(len(p.data)), C.bool(verify), C.bool(times != nil),
		C.uint64_t(limit), C.uintptr_t(token), &timing)
	runtime.KeepAlive(state)
	runtime.KeepAlive(gas)
	if int(done) != len(p.ops) {
		return 0, 0, fmt.Errorf("native store replay stopped at operation %d of %d", done, len(p.ops))
	}
	if times != nil {
		for i, elapsed := range timing.ops_ns {
			times[i] += uint64(elapsed)
		}
	}
	return uint64(timing.wall_ns), uint64(timing.gas_used), nil
}
