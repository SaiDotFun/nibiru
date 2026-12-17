//go:build wasmbench && cgo && !nolink_libwasmvm

package wasmvm

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/internal/api"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
)

// BenchRawVM exposes the bytes and VM gas that the normal Go binding receives
// before decoding. It uses the same FFI entry points and Go decoder.
type BenchRawVM struct {
	*VM
}

type benchObserver interface {
	ObserveRaw(response []byte, report wvm.GasReport, decodeGas uint64, err error)
}

func (vm BenchRawVM) raw(entry string, code Checksum, env wvm.Env, info *wvm.MessageInfo, msg []byte,
	store KVStore, goAPI GoAPI, querier Querier, meter GasMeter, limit uint64, cost wvm.UFraction, result any,
) (uint64, error) {
	envBytes, err := json.Marshal(env)
	if err != nil {
		return 0, err
	}
	var infoBytes []byte
	if info != nil {
		infoBytes, err = json.Marshal(info)
		if err != nil {
			return 0, err
		}
	}

	observer, timed := querier.(interface{ ObserveRawTime(time.Duration) })
	var started time.Time
	if timed {
		started = time.Now()
	}
	var raw []byte
	var gas wvm.GasReport
	core := vm.VM
	switch entry {
	case "instantiate", "execute":
		call := api.Instantiate
		if entry == "execute" {
			call = api.Execute
		}
		raw, gas, err = call(core.cache, code, envBytes, infoBytes, msg, &meter, store, &goAPI, &querier, limit, core.printDebug)
	case "migrate", "sudo", "reply", "query":
		call := api.Migrate
		switch entry {
		case "sudo":
			call = api.Sudo
		case "reply":
			call = api.Reply
		case "query":
			call = api.Query
		}
		raw, gas, err = call(core.cache, code, envBytes, msg, &meter, store, &goAPI, &querier, limit, core.printDebug)
	default:
		panic("unexpected benchmark VM entry point " + entry)
	}

	if timed {
		observer.ObserveRawTime(time.Since(started))
	}
	if err != nil {
		querier.(benchObserver).ObserveRaw(raw, gas, 0, err)
		return gas.UsedInternally, err
	}
	vmGas := gas
	err = DeserializeResponse(limit, cost, &gas, raw, result)
	querier.(benchObserver).ObserveRaw(raw, vmGas, gas.UsedInternally-vmGas.UsedInternally, nil)
	return gas.UsedInternally, err
}

func (vm BenchRawVM) response(entry string, code Checksum, env wvm.Env, info *wvm.MessageInfo, msg []byte,
	store KVStore, goAPI GoAPI, querier Querier, meter GasMeter, limit uint64, cost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	var result wvm.ContractResult
	gas, err := vm.raw(entry, code, env, info, msg, store, goAPI, querier, meter, limit, cost, &result)
	if err == nil && result.Err != "" {
		if entry == "sudo" {
			err = &wvm.ContractError{Message: result.Err}
		} else {
			err = fmt.Errorf("%s", result.Err)
		}
	}
	if err != nil {
		return nil, gas, err
	}
	return result.Ok, gas, nil
}

func (vm BenchRawVM) Instantiate(code Checksum, env wvm.Env, info wvm.MessageInfo, msg []byte,
	store KVStore, goAPI GoAPI, querier Querier, meter GasMeter, limit uint64, cost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	return vm.response("instantiate", code, env, &info, msg, store, goAPI, querier, meter, limit, cost)
}

func (vm BenchRawVM) Execute(code Checksum, env wvm.Env, info wvm.MessageInfo, msg []byte,
	store KVStore, goAPI GoAPI, querier Querier, meter GasMeter, limit uint64, cost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	return vm.response("execute", code, env, &info, msg, store, goAPI, querier, meter, limit, cost)
}

func (vm BenchRawVM) Migrate(code Checksum, env wvm.Env, msg []byte,
	store KVStore, goAPI GoAPI, querier Querier, meter GasMeter, limit uint64, cost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	return vm.response("migrate", code, env, nil, msg, store, goAPI, querier, meter, limit, cost)
}

func (vm BenchRawVM) Sudo(code Checksum, env wvm.Env, msg []byte,
	store KVStore, goAPI GoAPI, querier Querier, meter GasMeter, limit uint64, cost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	return vm.response("sudo", code, env, nil, msg, store, goAPI, querier, meter, limit, cost)
}

func (vm BenchRawVM) Reply(code Checksum, env wvm.Env, reply wvm.Reply,
	store KVStore, goAPI GoAPI, querier Querier, meter GasMeter, limit uint64, cost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	msg, err := json.Marshal(reply)
	if err != nil {
		return nil, 0, err
	}
	return vm.response("reply", code, env, nil, msg, store, goAPI, querier, meter, limit, cost)
}

func (vm BenchRawVM) Query(code Checksum, env wvm.Env, msg []byte,
	store KVStore, goAPI GoAPI, querier Querier, meter GasMeter, limit uint64, cost wvm.UFraction,
) ([]byte, uint64, error) {
	var result wvm.QueryResponse
	gas, err := vm.raw("query", code, env, nil, msg, store, goAPI, querier, meter, limit, cost, &result)
	if err == nil && result.Err != "" {
		err = fmt.Errorf("%s", result.Err)
	}
	if err != nil {
		return nil, gas, err
	}
	return result.Ok, gas, nil
}
