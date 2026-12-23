//go:build wasmbench && cgo && !nolink_libwasmvm

package wasmbench

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

type traceCall struct {
	Schema      string        `json:"schema"`
	ID          int           `json:"id"`
	Parent      *int          `json:"parent"`
	Checksum    string        `json:"checksum"`
	Entry       string        `json:"entry"`
	Env         []byte        `json:"env"`
	Info        []byte        `json:"info"`
	Message     []byte        `json:"msg"`
	GasLimit    uint64        `json:"gas_limit"`
	PrefixLen   int           `json:"prefix_len"`
	Storage     [][2][]byte   `json:"storage"`
	Queries     []*traceQuery `json:"queries"`
	Response    []byte        `json:"response"`
	Error       *string       `json:"error"`
	InternalGas uint64        `json:"wasm_internal_gas"`
	ExternalGas uint64        `json:"wasm_external_gas"`
	Deserialize uint64        `json:"deserialize_gas"`
	HostError   string        `json:"host_error,omitempty"`
}

type traceQuery struct {
	Request  wvm.QueryRequest  `json:"request"`
	Response wvm.QuerierResult `json:"response"`
	GasLimit uint64            `json:"gas_limit"`
	GasUsed  uint64            `json:"gas_used"`
	Child    *int              `json:"child"`
}

type CallIdentity struct {
	Entry    string `json:"entry"`
	Checksum string `json:"checksum"`
	Parent   *int   `json:"parent"`
}

type Timing struct {
	TotalNS uint64            `json:"total_ns"`
	EntryNS map[string]uint64 `json:"entry_ns"`
}

func (span *Timing) add(entry string, elapsed uint64) {
	if span.EntryNS == nil {
		span.EntryNS = make(map[string]uint64)
	}
	span.TotalNS += elapsed
	span.EntryNS[entry] += elapsed
}

// Timer measures both boundaries during a sweep without the trace recorder.
type Timer struct {
	Raw      Timing         `json:"raw"`
	Host     Timing         `json:"host"`
	Sequence []CallIdentity `json:"sequence"`
	parent   *int
	children *uint64
}

func (t *Timer) Wrap(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
	return WrapEngine(wasmvm.BenchRawVM{VM: engine.(*wasmvm.VM)}, t)
}

type timedQuerier struct {
	wasmvm.Querier
	raw time.Duration
}

func (*timedQuerier) ObserveRaw([]byte, wvm.GasReport, uint64, error) {}
func (q *timedQuerier) ObserveRawTime(elapsed time.Duration)          { q.raw = elapsed }

func (t *Timer) Before(call Call, callbacks Callbacks) (Callbacks, func(any, uint64, error)) {
	id := len(t.Sequence)
	t.Sequence = append(t.Sequence, CallIdentity{Entry: call.EntryPoint, Checksum: hex.EncodeToString(call.Checksum), Parent: t.parent})
	parentID := t.parent
	t.parent = &id
	var nested uint64
	parent := t.children
	t.children = &nested
	querier := &timedQuerier{Querier: callbacks.Querier}
	callbacks.Querier = querier
	started := time.Now()
	return callbacks, func(_ any, _ uint64, _ error) {
		elapsed := uint64(time.Since(started))
		t.children = parent
		t.parent = parentID
		if parent != nil {
			*parent += elapsed
		}
		t.Host.add(call.EntryPoint, elapsed-nested)
		t.Raw.add(call.EntryPoint, uint64(querier.raw)-nested)
	}
}

// Trace records one serial sweep when Active is true. Snapshot receives the
// original Go querier and returns an unmetered iterator over its live state.
type Trace struct {
	Active   bool
	Snapshot func(querier wasmvm.Querier, address string) (wvm.Iterator, int)
	engine   wasmtypes.WasmEngine
	calls    []*traceCall
	active   *traceCall
	pending  *traceQuery
}

func (t *Trace) Wrap(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
	t.engine = engine
	vm, ok := engine.(*wasmvm.VM)
	if !ok {
		panic("trace requires the native wasmvm engine")
	}
	return WrapEngine(wasmvm.BenchRawVM{VM: vm}, t)
}

func (t *Trace) Before(call Call, callbacks Callbacks) (Callbacks, func(any, uint64, error)) {
	// BenchRawVM also needs a querier carrying the observer during setup.
	wrapped := &traceQuerier{Querier: callbacks.Querier, trace: t}
	callbacks.Querier = wrapped
	if !t.Active {
		return callbacks, nil
	}

	row := &traceCall{
		Schema: "wbb/vm-call/v1", ID: len(t.calls), Checksum: hex.EncodeToString(call.Checksum),
		Entry: call.EntryPoint, Env: traceJSON(call.Env), GasLimit: call.GasLimit,
		Storage: make([][2][]byte, 0), Queries: make([]*traceQuery, 0),
	}
	if call.Info != nil {
		row.Info = traceJSON(call.Info)
	}
	if msg, ok := call.Message.([]byte); ok {
		row.Message = bytes.Clone(msg)
	} else {
		row.Message = traceJSON(call.Message)
	}
	parent := t.active
	if parent != nil {
		if t.pending == nil || t.pending.Child != nil {
			panic("nested VM call outside a single smart query")
		}
		row.Parent = &parent.ID
		t.pending.Child = &row.ID
	}
	t.calls = append(t.calls, row)

	iter, prefixLen := t.Snapshot(wrapped.Querier, call.Env.Contract.Address)
	row.PrefixLen = prefixLen
	for ; iter.Valid(); iter.Next() {
		row.Storage = append(row.Storage, [2][]byte{bytes.Clone(iter.Key()), bytes.Clone(iter.Value())})
	}
	if err := iter.Close(); err != nil {
		panic(err)
	}

	wrapped.call = row
	t.active = row
	return callbacks, func(_ any, _ uint64, err error) {
		t.active = parent
		if err != nil {
			row.HostError = err.Error()
		}
	}
}

func traceJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

type traceQuerier struct {
	wasmvm.Querier
	trace *Trace
	call  *traceCall
}

func (q *traceQuerier) Query(request wvm.QueryRequest, gasLimit uint64) ([]byte, error) {
	if q.call == nil {
		return q.Querier.Query(request, gasLimit)
	}
	row := &traceQuery{Request: request, GasLimit: gasLimit}
	q.call.Queries = append(q.call.Queries, row)
	saved := q.trace.pending
	q.trace.pending = row
	defer func() { q.trace.pending = saved }()
	before := q.GasConsumed()
	response, err := q.Querier.Query(request, gasLimit)
	row.GasUsed = q.GasConsumed() - before
	row.Response = wvm.ToQuerierResult(response, err)
	return response, err
}

func (q *traceQuerier) ObserveRaw(response []byte, report wvm.GasReport, decodeGas uint64, err error) {
	if q.call == nil {
		return
	}
	q.call.Response = response
	q.call.InternalGas = report.UsedInternally
	q.call.ExternalGas = report.UsedExternally
	q.call.Deserialize = decodeGas
	if err != nil {
		message := err.Error()
		q.call.Error = &message
	}
}

// Write emits the trace in call start order and saves each referenced module
// under its checksum.
func (t *Trace) Write(output io.Writer, wasmDir string) error {
	if len(t.calls) == 0 {
		return fmt.Errorf("no VM calls recorded")
	}
	if err := os.MkdirAll(wasmDir, 0o755); err != nil {
		return err
	}
	written := make(map[string]bool)
	encoder := json.NewEncoder(output)
	for _, call := range t.calls {
		if !written[call.Checksum] {
			checksum, err := hex.DecodeString(call.Checksum)
			if err != nil {
				return err
			}
			code, err := t.engine.GetCode(checksum)
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(wasmDir, call.Checksum+".wasm"), code, 0o644); err != nil {
				return err
			}
			written[call.Checksum] = true
		}
		if err := encoder.Encode(call); err != nil {
			return err
		}
	}
	return nil
}
