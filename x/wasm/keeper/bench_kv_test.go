package keeper

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// BenchKVStats accumulates diagnostics for one serial replay.
type BenchKVStats struct {
	Calls, Reads, RequestBytes, ResponseBytes uint64
	ValidateNS, StoreNS, EncodeNS             uint64
}

type benchKVGrant struct {
	caller sdk.AccAddress
	bank   *storetypes.KVStoreKey
	stats  *BenchKVStats
}

type benchKVContextKey struct{}

// WithBenchKV grants only the fixture contract access to bank balance records.
// Passing nil stats leaves clock reads out of the measured workload.
func WithBenchKV(ctx sdk.Context, caller sdk.AccAddress, bankKey *storetypes.KVStoreKey, stats *BenchKVStats) sdk.Context {
	return ctx.WithValue(benchKVContextKey{}, benchKVGrant{bytes.Clone(caller), bankKey, stats})
}

func benchBalanceKey(key []byte) bool {
	if !bytes.HasPrefix(key, banktypes.BalancesPrefix) {
		return false
	}
	addr, denom, err := banktypes.AddressAndDenomFromBalancesStore(key[len(banktypes.BalancesPrefix):])
	return err == nil && sdk.VerifyAddressFormat(addr) == nil && sdk.ValidateDenom(denom) == nil
}

// ModuleKVRead implements the optional callback only in the keeper test binary.
// Section lengths follow their data, so scan backwards before reading in request order.
func (q QueryHandler) ModuleKVRead(request []byte, gasLimit uint64) ([]byte, error) {
	meter := sdk.NewGasMeter(q.gasRegister.FromWasmVMGas(gasLimit))
	defer func() { q.Ctx.GasMeter().ConsumeGas(meter.GasConsumed(), "benchmark module KV") }()
	// Experimental wire cost of one SDK gas per byte, in addition to metered Get.
	meter.ConsumeGas(uint64(len(request))+1, "benchmark KV request")
	grant, ok := q.Ctx.Value(benchKVContextKey{}).(benchKVGrant)
	if !ok || len(grant.caller) == 0 || !bytes.Equal(grant.caller, q.Caller) || grant.bank == nil || grant.bank.Name() != banktypes.StoreKey {
		return nil, errors.New("benchmark module KV denied")
	}
	stats := grant.stats
	var start time.Time
	if stats != nil {
		stats.Calls++
		stats.RequestBytes += uint64(len(request))
		start = time.Now()
	}
	if len(request) < 2 || len(request) > 64<<10 || request[0] != 1 {
		return nil, errors.New("invalid benchmark bank request")
	}
	// Every section begins below 64 KiB.
	var offsets [2048]uint16
	count := 0
	for end := len(request); end > 1; {
		if count == len(offsets) || end < 5 {
			return nil, errors.New("invalid benchmark KV sections")
		}
		end -= 4
		size := binary.BigEndian.Uint32(request[end:])
		if size == 0 || size > uint32(end-1) {
			return nil, errors.New("invalid benchmark KV length")
		}
		end -= int(size)
		offsets[count] = uint16(end)
		count++
	}
	if stats != nil {
		stats.ValidateNS += uint64(time.Since(start))
		start = time.Now()
	}
	store := q.Ctx.WithGasMeter(meter).KVStore(grant.bank)
	if stats != nil {
		stats.StoreNS += uint64(time.Since(start))
	}
	response := make([]byte, 0, count*8)
	for i := count - 1; i >= 0; i-- {
		begin := int(offsets[i])
		end := len(request) - 4
		if i > 0 {
			end = int(offsets[i-1]) - 4
		}
		key := request[begin:end]
		if stats != nil {
			start = time.Now()
		}
		allowed := benchBalanceKey(key)
		if stats != nil {
			stats.ValidateNS += uint64(time.Since(start))
			start = time.Now()
		}
		status := byte(2)
		var value []byte
		if allowed {
			value = store.Get(key)
			status = 0
			if value == nil {
				status = 1
			}
			if stats != nil {
				stats.Reads++
			}
		}
		if stats != nil {
			stats.StoreNS += uint64(time.Since(start))
			start = time.Now()
		}
		if len(value) > 1<<20-5-len(response) {
			return nil, errors.New("benchmark KV response too large")
		}
		meter.ConsumeGas(uint64(len(value)+5), "benchmark KV result")
		response = append(response, status)
		response = append(response, value...)
		response = binary.BigEndian.AppendUint32(response, uint32(1+len(value)))
		if stats != nil {
			stats.EncodeNS += uint64(time.Since(start))
		}
	}
	if stats != nil {
		stats.ResponseBytes += uint64(len(response))
	}
	return response, nil
}

func benchSections(parts ...[]byte) []byte {
	var result []byte
	for _, part := range parts {
		result = binary.BigEndian.AppendUint32(append(result, part...), uint32(len(part)))
	}
	return result
}

func TestBenchKVRead(t *testing.T) {
	bank := storetypes.NewKVStoreKey(banktypes.StoreKey)
	base := testutil.DefaultContext(bank, storetypes.NewTransientStoreKey("transient"))
	caller := sdk.AccAddress(bytes.Repeat([]byte{1}, 20))
	key := banktypes.CreatePrefixedAccountStoreKey(caller, []byte("unibi"))
	missing := banktypes.CreatePrefixedAccountStoreKey(caller, []byte("uosmo"))
	req := append([]byte{1}, benchSections(key)...)
	gas := types.NewDefaultWasmGasRegister()
	query := func(ctx sdk.Context) QueryHandler { return NewQueryHandler(ctx, nil, caller, gas) }
	authorized := WithBenchKV(base, caller, bank, nil)
	t.Run("caller and store", func(t *testing.T) {
		for _, ctx := range []sdk.Context{
			base,
			WithBenchKV(base, sdk.AccAddress{2}, bank, nil),
			WithBenchKV(base, caller, storetypes.NewKVStoreKey("other"), nil),
		} {
			before := ctx.GasMeter().GasConsumed()
			_, err := query(ctx).ModuleKVRead(req, math.MaxUint64)
			require.Error(t, err)
			require.Greater(t, ctx.GasMeter().GasConsumed(), before)
		}
	})
	t.Run("uncommitted writes and rollback", func(t *testing.T) {
		child, _ := authorized.CacheContext()
		child.KVStore(bank).Set(key, []byte("42"))
		child.KVStore(bank).Set(banktypes.ParamsKey, []byte("forbidden"))
		stats := new(BenchKVStats)
		handler := query(WithBenchKV(child, caller, bank, stats))
		request := append([]byte{1}, benchSections(key, banktypes.ParamsKey, missing, key, key[:3], key[:22])...)
		got, err := handler.ModuleKVRead(request, math.MaxUint64)
		require.NoError(t, err)
		present := []byte{0, '4', '2'}
		denied := []byte{2}
		require.Equal(t, benchSections(present, denied, []byte{1}, present, denied, denied), got)
		require.Equal(t, uint64(3), stats.Reads)
		require.Equal(t, uint64(1), stats.Calls)
		require.Equal(t, uint64(len(request)), stats.RequestBytes)
		require.Equal(t, uint64(len(got)), stats.ResponseBytes)
		got, err = query(authorized).ModuleKVRead(req, math.MaxUint64)
		require.NoError(t, err)
		require.Equal(t, benchSections([]byte{1}), got)
	})
	t.Run("request limits and malformed sections", func(t *testing.T) {
		handler := query(authorized)
		full := append([]byte{1}, benchSections(make([]byte, (64<<10)-5))...)
		many := append([]byte{1}, bytes.Repeat(benchSections(key), 2048)...)
		for _, valid := range [][]byte{full, many} {
			_, err := handler.ModuleKVRead(valid, math.MaxUint64)
			require.NoError(t, err)
		}
		for _, invalid := range [][]byte{
			nil,
			{1},
			{1, 0},
			{1, 0, 0, 0, 0},
			{1, 255, 255, 255, 255},
			append([]byte{2}, req[1:]...),
			append([]byte{1}, benchSections(make([]byte, (64<<10)-4))...),
			append(many, benchSections(key)...),
		} {
			_, err := handler.ModuleKVRead(invalid, math.MaxUint64)
			require.Error(t, err)
		}
	})
	t.Run("response limits", func(t *testing.T) {
		child, _ := authorized.CacheContext()
		handler := query(child)
		child.KVStore(bank).Set(key, make([]byte, (1<<20)-5))
		got, err := handler.ModuleKVRead(req, math.MaxUint64)
		require.NoError(t, err)
		require.Len(t, got, 1<<20)
		child.KVStore(bank).Set(key, make([]byte, (1<<20)-4))
		got, err = handler.ModuleKVRead(req, math.MaxUint64)
		require.Error(t, err)
		require.Nil(t, got)
	})
	t.Run("gas exhausted during second read", func(t *testing.T) {
		handler := query(authorized)
		before := base.GasMeter().GasConsumed()
		_, err := handler.ModuleKVRead(req, math.MaxUint64)
		require.NoError(t, err)
		cost := base.GasMeter().GasConsumed() - before
		require.GreaterOrEqual(t, cost, storetypes.KVGasConfig().ReadCostFlat)
		before = base.GasMeter().GasConsumed()
		require.Panics(t, func() {
			_, _ = handler.ModuleKVRead(append([]byte{1}, benchSections(key, key)...), gas.ToWasmVMGas(cost+100))
		})
		require.Greater(t, base.GasMeter().GasConsumed()-before, cost+100)
	})
}
