package keeper

import (
	"bytes"
	"encoding/binary"
	"math"
	"strings"
	"testing"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func moduleHandler(t *testing.T) QueryHandler {
	t.Helper()
	keys := sdk.NewKVStoreKeys("bank", "staking", "slashing", "wasm")
	db := dbm.NewMemDB()
	cms := store.NewCommitMultiStore(db)
	for _, key := range keys {
		cms.MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, cms.LoadLatestVersion())
	ctx := sdk.NewContext(cms, tmproto.Header{}, false, log.NewNopLogger())
	k := Keeper{gasRegister: types.NewDefaultWasmGasRegister()}
	WithModuleKVStores(keys).apply(&k)
	return k.newQueryHandler(ctx, nil)
}

func moduleGroup(module byte, keys ...string) []byte {
	b := binary.BigEndian.AppendUint16([]byte{module}, uint16(len(keys)))
	for _, k := range keys {
		b = binary.BigEndian.AppendUint16(b, uint16(len(k)))
		b = append(b, k...)
	}
	return b
}

func moduleRequest(groups ...[]byte) []byte {
	return bytes.Join(append([][]byte{{1}}, groups...), nil)
}

func mustReadModule(t *testing.T, q QueryHandler, request []byte) []byte {
	t.Helper()
	b, err := q.ModuleKVRead(request, math.MaxUint64)
	require.NoError(t, err)
	return b
}

type countingStores struct {
	storetypes.MultiStore
	resolutions map[string]int
}

func (s countingStores) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	s.resolutions[key.Name()]++
	return s.MultiStore.GetKVStore(key)
}

func TestModuleKVRead(t *testing.T) {
	q := moduleHandler(t)
	for i, v := range []string{"b", "s", "l"} {
		q.Ctx.KVStore(q.moduleStores[i+1]).Set([]byte("a"), []byte(v))
	}
	q.Ctx.KVStore(q.moduleStores[1]).Set([]byte("x"), []byte{})
	stores := countingStores{q.Ctx.MultiStore(), map[string]int{}}
	q.Ctx = q.Ctx.WithMultiStore(stores)
	request := moduleRequest(moduleGroup(1, "a", "?", "x"), moduleGroup(2, "a"), moduleGroup(3, "a"), moduleGroup(1, "a"))
	require.Equal(t, []byte{
		1, 0, 0, 6,
		0, 0, 0, 0, 1, 'b',
		1, 0, 0, 0, 0,
		0, 0, 0, 0, 0,
		0, 0, 0, 0, 1, 's',
		0, 0, 0, 0, 1, 'l',
		0, 0, 0, 0, 1, 'b',
	}, mustReadModule(t, q, request))
	require.Equal(t, map[string]int{"bank": 1, "staking": 1, "slashing": 1}, stores.resolutions)
}

func TestModuleKVReadContext(t *testing.T) {
	q := moduleHandler(t)
	key := q.moduleStores[1]
	cms := q.Ctx.MultiStore().(storetypes.CommitMultiStore)
	q.Ctx.KVStore(key).Set([]byte("a"), []byte("1"))
	first := cms.Commit()
	q.Ctx.KVStore(key).Set([]byte("a"), []byte("2"))
	cms.Commit()
	req := moduleRequest(moduleGroup(1, "a"))
	sub := q
	sub.Ctx, _ = q.Ctx.CacheContext()
	sub.Ctx.KVStore(key).Delete([]byte("a"))
	require.Equal(t, []byte{1, 0, 0, 1, 1, 0, 0, 0, 0}, mustReadModule(t, sub, req))
	require.Equal(t, []byte{1, 0, 0, 1, 0, 0, 0, 0, 1, '2'}, mustReadModule(t, q, req))
	old, err := cms.CacheMultiStoreWithVersion(first.Version)
	require.NoError(t, err)
	q.Ctx = q.Ctx.WithMultiStore(old)
	require.Equal(t, []byte{1, 0, 0, 1, 0, 0, 0, 0, 1, '1'}, mustReadModule(t, q, req))
}

func TestModuleKVReadLimits(t *testing.T) {
	q := moduleHandler(t)
	exact := moduleRequest(moduleGroup(1, strings.Repeat("k", maxModuleRequest-6)))
	require.Len(t, exact, maxModuleRequest)
	require.Equal(t, []byte{1, 0, 0, 1, 1, 0, 0, 0, 0}, mustReadModule(t, q, exact))
	keys := make([]string, maxModuleKeys)
	for i := range keys {
		keys[i] = "k"
	}
	full := moduleRequest(moduleGroup(1, keys...))
	require.Len(t, mustReadModule(t, q, full), 4+5*maxModuleKeys)
	good := moduleGroup(1, "a")
	for i, req := range [][]byte{
		nil,
		{1},
		{2, 1, 0, 1, 0, 1, 'a'},
		{1, 1},
		{1, 1, 0},
		{1, 1, 0, 0},
		{1, 1, 0, 1, 0},
		{1, 1, 0, 1, 0, 2, 'a'},
		moduleRequest(moduleGroup(1, "")), moduleRequest(good, []byte{1}),
		moduleRequest(good, moduleGroup(0, "x")), moduleRequest(good, moduleGroup(4, "x")),
		moduleRequest(good, moduleGroup(255, "x")), append(full, good...), append(exact, 0),
	} {
		meter := q.Ctx.GasMeter()
		before := meter.GasConsumed()
		b, err := q.ModuleKVRead(req, math.MaxUint64)
		require.Error(t, err, "case %d", i)
		require.Nil(t, b)
		// No store reads, even when a valid group precedes the invalid one.
		require.Equal(t, uint64(len(req))+1, meter.GasConsumed()-before)
	}
	q.moduleStores = moduleKVStores{}
	_, err := q.ModuleKVRead(moduleRequest(good), math.MaxUint64)
	require.ErrorIs(t, err, errUnknownModule)
}

func TestModuleKVContinuation(t *testing.T) {
	q := moduleHandler(t)
	store := q.Ctx.KVStore(q.moduleStores[1])
	value := bytes.Repeat([]byte{7}, maxModuleResponse-9)
	store.Set([]byte("a"), value)
	exact := mustReadModule(t, q, moduleRequest(moduleGroup(1, "a")))
	require.Len(t, exact, maxModuleResponse)
	require.Equal(t, []byte{1, 0, 0, 1}, exact[:4])
	require.Equal(t, value, exact[9:])
	for _, req := range [][]byte{moduleRequest(moduleGroup(1, "a", "b")), moduleRequest(moduleGroup(1, "a"), moduleGroup(2, "b"))} {
		part := mustReadModule(t, q, req)
		require.Equal(t, []byte{1, 1, 0, 1}, part[:4])
		require.Equal(t, exact[4:], part[4:])
	}
	store.Set([]byte("a"), append(value, 1))
	_, err := q.ModuleKVRead(moduleRequest(moduleGroup(1, "a")), math.MaxUint64)
	require.ErrorIs(t, err, errModuleValueSize)
}

func TestModuleKVGas(t *testing.T) {
	q := moduleHandler(t)
	req := moduleRequest(moduleGroup(1, "a"))
	cfg := q.Ctx.KVGasConfig()
	cost := uint64(len(req)+1+9) + cfg.ReadCostFlat + cfg.ReadCostPerByte
	q.Ctx = q.Ctx.WithGasMeter(sdk.NewGasMeter(2 * cost))
	_, err := q.ModuleKVRead(req, q.gasRegister.ToWasmVMGas(cost))
	require.NoError(t, err)
	require.Equal(t, cost, q.Ctx.GasMeter().GasConsumed())
	require.Panics(t, func() { _, _ = q.ModuleKVRead(req, q.gasRegister.ToWasmVMGas(cost-1)) })
	require.Equal(t, 2*cost, q.Ctx.GasMeter().GasConsumed())
	require.Panics(t, func() { _, _ = q.ModuleKVRead(req, math.MaxUint64) })
}
