//go:build wasmbench

package wasmbench

import (
	"encoding/json"
	"errors"
	"maps"

	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
)

var entryPoints = []string{"execute", "sudo", "query", "reply"}
var queryKinds = []string{"smart", "raw", "bank", "stargate", "other", "invalid"}

// CallCounts describes one Go-to-VM entry, including entries inside a querier
// callback. Each entry owns its callbacks, even while a nested call runs.
type CallCounts struct {
	CountedCall
	Metrics map[string]uint64 `json:"metrics"`
}

// CountedCall identifies a VM entry within one replay. Parent is nil when no
// other VM entry is active, including replies dispatched after a VM returns.
type CountedCall struct {
	Index      int    `json:"index"`
	EntryPoint string `json:"entry_point"`
	Contract   string `json:"contract"`
	Parent     *int   `json:"parent"`
}

// Counts implements Decorator for an untimed replay. Enable scopes recording
// to the workload so setup and state verification do not enter the totals.
type Counts struct {
	Enabled        bool
	Calls          []*CallCounts
	ContractLabels map[string]string

	current *CallCounts
}

func (c *Counts) Before(call Call, cb Callbacks) (Callbacks, func(any, uint64, error)) {
	if !c.Enabled {
		return cb, nil
	}
	m := make(map[string]uint64)
	info := CountedCall{Index: len(c.Calls) + 1, EntryPoint: call.EntryPoint, Contract: call.Env.Contract.Address}
	if label := c.ContractLabels[info.Contract]; label != "" {
		info.Contract = label
	}
	parent := c.current
	if parent != nil {
		info.Parent = &parent.Index
	}
	c.current = &CallCounts{CountedCall: info, Metrics: m}
	c.Calls = append(c.Calls, c.current)
	entry := "vm_" + call.EntryPoint
	m[entry+"_calls"]++
	m[entry+"_message_bytes"] += messageSize(call.Message)
	m["vm_calls"]++
	if parent == nil {
		m["vm_root_calls"]++
	} else {
		m["vm_nested_calls"]++
	}
	cb.Store = countedStore{cb.Store, m}
	cb.Querier = &countedQuerier{Querier: cb.Querier, m: m}
	cb.GasMeter = countedGasMeter{cb.GasMeter, m}
	api := cb.API
	cb.API = wvm.GoAPI{
		HumanAddress: func(src []byte) (string, uint64, error) {
			m["api_human_address_calls"]++
			dst, gas, err := api.HumanAddress(src)
			return dst, gas, err
		},
		CanonicalAddress: func(src string) ([]byte, uint64, error) {
			m["api_canonical_address_calls"]++
			dst, gas, err := api.CanonicalAddress(src)
			return dst, gas, err
		},
	}
	return cb, func(result any, _ uint64, err error) {
		c.current = parent
		size, available := responseSize(result, err)
		m[entry+"_response_bytes"] += size
		if !available {
			m["vm_response_unavailable_calls"]++
		}
	}
}

// Totals returns each metric, including zeroes for unused operations.
// Directional totals cover store and querier callback payloads.
func (c *Counts) Totals() map[string]uint64 {
	totals := map[string]uint64{
		"db_read_calls": 0, "db_read_key_bytes": 0, "db_read_value_bytes": 0,
		"db_write_calls": 0, "db_write_key_bytes": 0, "db_write_value_bytes": 0,
		"db_delete_calls": 0, "db_delete_key_bytes": 0, "db_delete_value_bytes": 0,
		"db_scan_ascending_calls": 0, "db_scan_ascending_bound_bytes": 0,
		"db_scan_descending_calls": 0, "db_scan_descending_bound_bytes": 0,
		"db_next_calls": 0, "db_next_steps": 0, "db_next_key_bytes": 0, "db_next_value_bytes": 0,
		"api_human_address_calls": 0, "api_canonical_address_calls": 0,
		"gas_meter_reads": 0, "querier_gas_meter_reads": 0,
		"vm_calls": 0, "vm_root_calls": 0, "vm_nested_calls": 0, "vm_response_unavailable_calls": 0,
	}
	for _, entry := range entryPoints {
		for _, suffix := range []string{"calls", "message_bytes", "response_bytes"} {
			totals["vm_"+entry+"_"+suffix] = 0
		}
	}
	for _, kind := range queryKinds {
		for _, suffix := range []string{"calls", "request_bytes", "response_bytes"} {
			totals["query_"+kind+"_"+suffix] = 0
		}
	}
	for _, call := range c.Calls {
		for key, value := range call.Metrics {
			totals[key] += value
		}
	}
	return withCallbackTotals(totals)
}

// Totals copies the call metrics and adds the same callback sums as the replay.
func (c CallCounts) Totals() map[string]uint64 {
	return withCallbackTotals(maps.Clone(c.Metrics))
}

func withCallbackTotals(totals map[string]uint64) map[string]uint64 {
	var queryCalls, requestBytes, responseBytes uint64
	for _, kind := range queryKinds {
		queryCalls += totals["query_"+kind+"_calls"]
		requestBytes += totals["query_"+kind+"_request_bytes"]
		responseBytes += totals["query_"+kind+"_response_bytes"]
	}
	totals["query_calls"] = queryCalls
	totals["boundary_crossings"] = queryCalls + totals["db_read_calls"] + totals["db_write_calls"] +
		totals["db_delete_calls"] + totals["db_scan_ascending_calls"] + totals["db_scan_descending_calls"] + totals["db_next_calls"]
	totals["rust_to_go_bytes"] = requestBytes + totals["db_read_key_bytes"] + totals["db_write_key_bytes"] +
		totals["db_write_value_bytes"] + totals["db_delete_key_bytes"] +
		totals["db_scan_ascending_bound_bytes"] + totals["db_scan_descending_bound_bytes"]
	totals["go_to_rust_bytes"] = responseBytes + totals["db_read_value_bytes"] + totals["db_next_key_bytes"] + totals["db_next_value_bytes"]
	return totals
}

func jsonSize(value any) uint64 {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return uint64(len(raw))
}

func messageSize(message any) uint64 {
	if raw, ok := message.([]byte); ok {
		return uint64(len(raw))
	}
	return jsonSize(message)
}

// The Go engine exposes decoded responses. Re-encode their CosmWasm envelope
// for the byte count. The Go engine can return an error without an envelope.
func responseSize(result any, err error) (uint64, bool) {
	var contractErr *wvm.ContractError
	if err != nil {
		if errors.As(err, &contractErr) {
			return jsonSize(wvm.ContractResult{Err: contractErr.Message}), true
		}
		return 0, false
	}
	switch reply := result.(type) {
	case []byte:
		return jsonSize(wvm.QueryResponse{Ok: reply}), true
	case *wvm.Response:
		if reply == nil {
			return 0, false
		}
		normalized := *reply
		if normalized.Messages == nil {
			normalized.Messages = []wvm.SubMsg{}
		}
		return jsonSize(wvm.ContractResult{Ok: &normalized}), true
	default:
		return jsonSize(map[string]any{"ok": result}), true
	}
}

type countedStore struct {
	wasmvm.KVStore
	m map[string]uint64
}

func (s countedStore) Get(key []byte) []byte {
	s.m["db_read_calls"]++
	s.m["db_read_key_bytes"] += uint64(len(key))
	value := s.KVStore.Get(key)
	s.m["db_read_value_bytes"] += uint64(len(value))
	return value
}

func (s countedStore) Set(key, value []byte) {
	s.m["db_write_calls"]++
	s.m["db_write_key_bytes"] += uint64(len(key))
	s.m["db_write_value_bytes"] += uint64(len(value))
	s.KVStore.Set(key, value)
}

func (s countedStore) Delete(key []byte) {
	s.m["db_delete_calls"]++
	s.m["db_delete_key_bytes"] += uint64(len(key))
	s.KVStore.Delete(key)
}

func (s countedStore) Iterator(start, end []byte) wvm.Iterator {
	s.m["db_scan_ascending_calls"]++
	s.m["db_scan_ascending_bound_bytes"] += uint64(len(start) + len(end))
	return countedIterator{s.KVStore.Iterator(start, end), s.m}
}

func (s countedStore) ReverseIterator(start, end []byte) wvm.Iterator {
	s.m["db_scan_descending_calls"]++
	s.m["db_scan_descending_bound_bytes"] += uint64(len(start) + len(end))
	return countedIterator{s.KVStore.ReverseIterator(start, end), s.m}
}

type countedIterator struct {
	wvm.Iterator
	m map[string]uint64
}

func (i countedIterator) Valid() bool {
	// cNext and nextPart each call Valid once, even at exhaustion.
	i.m["db_next_calls"]++
	return i.Iterator.Valid()
}

func (i countedIterator) Next() {
	i.Iterator.Next()
	i.m["db_next_steps"]++
}

func (i countedIterator) Key() []byte {
	key := i.Iterator.Key()
	i.m["db_next_key_bytes"] += uint64(len(key))
	return key
}

func (i countedIterator) Value() []byte {
	value := i.Iterator.Value()
	i.m["db_next_value_bytes"] += uint64(len(value))
	return value
}

type countedQuerier struct {
	wasmvm.Querier
	m    map[string]uint64
	kind string
}

func (q *countedQuerier) ObserveQuery(requestBytes int) func(int) {
	q.kind = "invalid"
	return func(responseBytes int) {
		prefix := "query_" + q.kind
		q.m[prefix+"_calls"]++
		q.m[prefix+"_request_bytes"] += uint64(requestBytes)
		q.m[prefix+"_response_bytes"] += uint64(responseBytes)
	}
}

func (q *countedQuerier) Query(request wvm.QueryRequest, limit uint64) ([]byte, error) {
	// Match keeper.QueryPlugins.HandleQuery and keeper.WasmQuerier precedence.
	switch {
	case request.Bank != nil:
		q.kind = "bank"
	case request.Custom != nil || request.IBC != nil || request.Staking != nil:
		q.kind = "other"
	case request.Stargate != nil:
		q.kind = "stargate"
	case request.Wasm != nil && request.Wasm.Smart != nil:
		q.kind = "smart"
	case request.Wasm != nil && request.Wasm.Raw != nil:
		q.kind = "raw"
	default:
		q.kind = "other"
	}
	return q.Querier.Query(request, limit)
}

func (q *countedQuerier) GasConsumed() uint64 {
	q.m["querier_gas_meter_reads"]++
	return q.Querier.GasConsumed()
}

type countedGasMeter struct {
	wasmvm.GasMeter
	m map[string]uint64
}

func (g countedGasMeter) GasConsumed() uint64 {
	g.m["gas_meter_reads"]++
	return g.GasMeter.GasConsumed()
}
