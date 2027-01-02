package keeper

import (
	"encoding/binary"
	"errors"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

const (
	moduleKVVersion    = 1
	maxModuleKeys      = 2048
	maxModuleRequest   = 64 << 10
	maxModuleResponse  = 1 << 20
	responseHeaderSize = 4 // version, continuation flag, u16 count
	resultHeaderSize   = 5 // presence status, u32 value length
)

// Indices are stable wire IDs. Zero is reserved.
type moduleKVStores [4]*storetypes.KVStoreKey

// WithModuleKVStores enables public, read-only access to the three persistent
// stores below. Copy only those capabilities out of the application's key map.
func WithModuleKVStores(keys map[string]*storetypes.KVStoreKey) Option {
	stores := moduleKVStores{
		1: keys[banktypes.StoreKey],
		2: keys[stakingtypes.StoreKey],
		3: keys[slashingtypes.StoreKey],
	}
	for _, key := range stores[1:] {
		if key == nil {
			panic("missing persistent store for Wasm module reads")
		}
	}
	return optsFn(func(k *Keeper) { k.moduleStores = stores })
}

type moduleKey struct {
	module byte
	offset uint16 // position of the length field in the bounded request
}

var (
	errInvalidModuleRequest = errors.New("invalid module KV request")
	errUnknownModule        = errors.New("module unavailable for KV reads")
	errModuleValueSize      = errors.New("module KV value exceeds response limit")
)

// Request v1 is a version byte followed by groups of (module, u16 count,
// repeated u16 length and key bytes). All integers are big endian. Validate
// even the suffix beyond a potential continuation before reading any values.
func (stores moduleKVStores) parse(request []byte, keys *[maxModuleKeys]moduleKey) (int, error) {
	if len(request) < 2 || len(request) > maxModuleRequest || request[0] != moduleKVVersion {
		return 0, errInvalidModuleRequest
	}
	count := 0
	for pos := 1; pos < len(request); {
		if len(request)-pos < 3 {
			return 0, errInvalidModuleRequest
		}
		module := request[pos]
		if int(module) >= len(stores) || stores[module] == nil {
			return 0, errUnknownModule
		}
		n := int(binary.BigEndian.Uint16(request[pos+1:]))
		pos += 3
		if n == 0 || n > maxModuleKeys-count {
			return 0, errInvalidModuleRequest
		}
		for range n {
			if len(request)-pos < 2 {
				return 0, errInvalidModuleRequest
			}
			size := int(binary.BigEndian.Uint16(request[pos:]))
			if size == 0 || size > len(request)-pos-2 {
				return 0, errInvalidModuleRequest
			}
			keys[count] = moduleKey{module: module, offset: uint16(pos)}
			count++
			pos += 2 + size
		}
	}
	return count, nil
}

// ModuleKVRead implements the binary Wasm import. It uses the current context
// so earlier transaction writes are visible. Only Get is reachable here.
func (q QueryHandler) ModuleKVRead(request []byte, gasLimit uint64) ([]byte, error) {
	meter := sdk.NewGasMeter(q.gasRegister.FromWasmVMGas(gasLimit))
	defer func() { q.Ctx.GasMeter().ConsumeGas(meter.GasConsumed(), "contract module KV read") }()
	// Charge one SDK gas per wire byte in addition to metered store reads.
	meter.ConsumeGas(uint64(len(request))+1, "module KV request")
	var keys [maxModuleKeys]moduleKey
	count, err := q.moduleStores.parse(request, &keys)
	if err != nil {
		return nil, err
	}

	ctx := q.Ctx.WithGasMeter(meter)
	var stores [len(q.moduleStores)]sdk.KVStore
	meter.ConsumeGas(responseHeaderSize, "module KV response")
	response := make([]byte, responseHeaderSize, responseHeaderSize+count*resultHeaderSize)
	response[0] = moduleKVVersion
	for i, key := range keys[:count] {
		if stores[key.module] == nil {
			stores[key.module] = ctx.KVStore(q.moduleStores[key.module])
		}
		offset := int(key.offset)
		length := int(binary.BigEndian.Uint16(request[offset:]))
		value := stores[key.module].Get(request[offset+2 : offset+2+length])
		if len(value) > maxModuleResponse-responseHeaderSize-resultHeaderSize {
			return nil, errModuleValueSize
		}
		if len(value) > maxModuleResponse-len(response)-resultHeaderSize {
			// The guest resumes at the first unreturned key. Its Get is metered
			// again on the next call. No cursor or state survives this request.
			response[1] = 1
			count = i
			break
		}
		meter.ConsumeGas(uint64(resultHeaderSize+len(value)), "module KV result")
		var status byte
		if value == nil {
			status = 1
		}
		response = append(response, status)
		response = binary.BigEndian.AppendUint32(response, uint32(len(value)))
		response = append(response, value...)
	}
	binary.BigEndian.PutUint16(response[2:], uint16(count))
	return response, nil
}
