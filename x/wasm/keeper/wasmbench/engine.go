//go:build wasmbench

// Package wasmbench decorates the Wasm engine for boundary benchmarks.
package wasmbench

import (
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// Call describes a VM entry point. Message is []byte for JSON entry points
// and the typed request for replies and IBC calls. Info is set for instantiate
// and execute.
type Call struct {
	EntryPoint string
	Checksum   wasmvm.Checksum
	Env        wvm.Env
	Info       *wvm.MessageInfo
	Message    any
	GasLimit   uint64
	DeserCost  wvm.UFraction
}

// Callbacks are the Go services the VM can call during one entry point.
type Callbacks struct {
	Store    wasmvm.KVStore
	API      wasmvm.GoAPI
	Querier  wasmvm.Querier
	GasMeter wasmvm.GasMeter
}

// Decorator can replace callbacks for a single call. The optional finish
// function receives the result, VM gas, and error before control returns to
// the keeper. Calls can nest through smart queries.
type Decorator interface {
	Before(call Call, callbacks Callbacks) (wrapped Callbacks, finish func(result any, gas uint64, err error))
}

// Passthrough leaves the VM callbacks intact.
type Passthrough struct{}

func (Passthrough) Before(_ Call, callbacks Callbacks) (Callbacks, func(any, uint64, error)) {
	return callbacks, nil
}

// WrapEngine delegates entry points to engine with callbacks from decorator.
// Non-entry-point methods go straight to engine.
func WrapEngine(engine wasmtypes.WasmEngine, decorator Decorator) wasmtypes.WasmEngine {
	return &wrappedEngine{WasmEngine: engine, decorator: decorator}
}

type wrappedEngine struct {
	wasmtypes.WasmEngine
	decorator Decorator
}

func (engine *wrappedEngine) Instantiate(
	checksum wasmvm.Checksum,
	env wvm.Env,
	info wvm.MessageInfo,
	initMsg []byte,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "instantiate", Checksum: checksum, Env: env, Info: &info, Message: initMsg, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.Instantiate(checksum, env, info, initMsg, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) Execute(
	code wasmvm.Checksum,
	env wvm.Env,
	info wvm.MessageInfo,
	executeMsg []byte,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "execute", Checksum: code, Env: env, Info: &info, Message: executeMsg, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.Execute(code, env, info, executeMsg, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) Query(
	code wasmvm.Checksum,
	env wvm.Env,
	queryMsg []byte,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) ([]byte, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "query", Checksum: code, Env: env, Message: queryMsg, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.Query(code, env, queryMsg, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) Migrate(
	checksum wasmvm.Checksum,
	env wvm.Env,
	migrateMsg []byte,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "migrate", Checksum: checksum, Env: env, Message: migrateMsg, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.Migrate(checksum, env, migrateMsg, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) Sudo(
	checksum wasmvm.Checksum,
	env wvm.Env,
	sudoMsg []byte,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "sudo", Checksum: checksum, Env: env, Message: sudoMsg, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.Sudo(checksum, env, sudoMsg, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) Reply(
	checksum wasmvm.Checksum,
	env wvm.Env,
	reply wvm.Reply,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "reply", Checksum: checksum, Env: env, Message: reply, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.Reply(checksum, env, reply, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) IBCChannelOpen(
	checksum wasmvm.Checksum,
	env wvm.Env,
	channel wvm.IBCChannelOpenMsg,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.IBC3ChannelOpenResponse, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "ibc_channel_open", Checksum: checksum, Env: env, Message: channel, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.IBCChannelOpen(checksum, env, channel, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) IBCChannelConnect(
	checksum wasmvm.Checksum,
	env wvm.Env,
	channel wvm.IBCChannelConnectMsg,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.IBCBasicResponse, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "ibc_channel_connect", Checksum: checksum, Env: env, Message: channel, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.IBCChannelConnect(checksum, env, channel, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) IBCChannelClose(
	checksum wasmvm.Checksum,
	env wvm.Env,
	channel wvm.IBCChannelCloseMsg,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.IBCBasicResponse, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "ibc_channel_close", Checksum: checksum, Env: env, Message: channel, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.IBCChannelClose(checksum, env, channel, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) IBCPacketReceive(
	checksum wasmvm.Checksum,
	env wvm.Env,
	packet wvm.IBCPacketReceiveMsg,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.IBCReceiveResult, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "ibc_packet_receive", Checksum: checksum, Env: env, Message: packet, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.IBCPacketReceive(checksum, env, packet, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) IBCPacketAck(
	checksum wasmvm.Checksum,
	env wvm.Env,
	ack wvm.IBCPacketAckMsg,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.IBCBasicResponse, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "ibc_packet_ack", Checksum: checksum, Env: env, Message: ack, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.IBCPacketAck(checksum, env, ack, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}

func (engine *wrappedEngine) IBCPacketTimeout(
	checksum wasmvm.Checksum,
	env wvm.Env,
	packet wvm.IBCPacketTimeoutMsg,
	store wasmvm.KVStore,
	goapi wasmvm.GoAPI,
	querier wasmvm.Querier,
	gasMeter wasmvm.GasMeter,
	gasLimit uint64,
	deserCost wvm.UFraction,
) (*wvm.IBCBasicResponse, uint64, error) {
	cb, finish := engine.decorator.Before(
		Call{EntryPoint: "ibc_packet_timeout", Checksum: checksum, Env: env, Message: packet, GasLimit: gasLimit, DeserCost: deserCost},
		Callbacks{Store: store, API: goapi, Querier: querier, GasMeter: gasMeter},
	)
	result, gas, err := engine.WasmEngine.IBCPacketTimeout(checksum, env, packet, cb.Store, cb.API, cb.Querier, cb.GasMeter, gasLimit, deserCost)
	if finish != nil {
		finish(result, gas, err)
	}
	return result, gas, err
}
