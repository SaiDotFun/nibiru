package parity

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"

	sdkerrors "cosmossdk.io/errors"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const vmGasLimit = 500_000_000 * wasmtypes.DefaultGasMultiplier

var deserCost = wvm.UFraction{Numerator: wasmtypes.DefaultGasMultiplier, Denominator: 1}

// vmHost runs the contract in the Wasm VM for the staking keeper's adapter. It
// does what the x/wasm keeper does for a registered role.
type vmHost struct {
	vm       *wasmvm.VM
	checksum wasmvm.Checksum
	key      storetypes.StoreKey
	k        *keeper.Keeper
	gas      map[string][]uint64
}

var contract = authtypes.NewModuleAddress("the x-staking instance")

func (h *vmHost) XContract(_ sdk.Context, role string) (sdk.AccAddress, bool) {
	return contract, role == keeper.ContractRole
}

func (h *vmHost) store(ctx sdk.Context) sdk.KVStore {
	return prefix.NewStore(ctx.KVStore(h.key), wasmtypes.GetContractStorePrefix(contract))
}

// Query answers the contract's one question: who is x/slashing.
func (h *vmHost) Query(request wvm.QueryRequest, _ uint64) ([]byte, error) {
	var query struct {
		XContract struct {
			Role string `json:"role"`
		} `json:"x_contract"`
	}
	if err := json.Unmarshal(request.Custom, &query); err != nil {
		return nil, err
	}
	if query.XContract.Role != "x/slashing" {
		return nil, fmt.Errorf("unexpected role %q", query.XContract.Role)
	}
	return json.Marshal(authtypes.NewModuleAddress("slashing").String())
}

func (h *vmHost) GasConsumed() uint64 { return 0 }

type vmGasMeter struct{ sdk.GasMeter }

func (m vmGasMeter) GasConsumed() uint64 {
	return m.GasMeter.GasConsumed() * wasmtypes.DefaultGasMultiplier
}

type entryPoint func(store wasmvm.KVStore, meter wasmvm.GasMeter) (*wvm.Response, uint64, error)

func (h *vmHost) run(ctx sdk.Context, msg []byte, call entryPoint) ([]byte, error) {
	meter := sdk.NewInfiniteGasMeter()
	res, used, err := call(wasmtypes.NewStoreAdapter(h.store(ctx.WithGasMeter(meter))), vmGasMeter{meter})
	if err != nil {
		return nil, sdkerrors.Wrap(wasmtypes.ErrExecuteFailed, err.Error())
	}
	var name map[string]json.RawMessage
	if err := json.Unmarshal(msg, &name); err != nil {
		return nil, err
	}
	for key := range name {
		h.gas[key] = append(h.gas[key], meter.GasConsumed()+used/wasmtypes.DefaultGasMultiplier)
	}
	for _, message := range res.Messages {
		if _, err := h.k.HandleContractMessage(ctx, message.Msg.Custom); err != nil {
			return nil, err
		}
	}
	return res.Data, nil
}

func (h *vmHost) Sudo(ctx sdk.Context, _ sdk.AccAddress, msg []byte) ([]byte, error) {
	return h.run(ctx, msg, func(store wasmvm.KVStore, meter wasmvm.GasMeter) (*wvm.Response, uint64, error) {
		return h.vm.Sudo(h.checksum, wasmtypes.NewEnv(ctx, contract), msg, store, wasmvm.GoAPI{}, h, meter, vmGasLimit, deserCost)
	})
}

func (h *vmHost) ExecuteXWithSigner(ctx sdk.Context, _ string, signer sdk.AccAddress, msg []byte, funds sdk.Coins) ([]byte, error) {
	return h.run(ctx, msg, func(store wasmvm.KVStore, meter wasmvm.GasMeter) (*wvm.Response, uint64, error) {
		return h.vm.Execute(h.checksum, wasmtypes.NewEnv(ctx, contract), wasmtypes.NewInfo(signer, funds), msg,
			store, wasmvm.GoAPI{}, h, meter, vmGasLimit, deserCost)
	})
}

// slashing calls the contract as x/slashing and returns the decoded reply.
func (h *vmHost) slashing(ctx sdk.Context, msg obj) (any, error) {
	bz, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	reply, err := h.ExecuteXWithSigner(ctx, keeper.ContractRole, authtypes.NewModuleAddress("slashing"), bz, nil)
	if err != nil || len(reply) == 0 {
		return nil, err
	}
	var data any
	return data, json.Unmarshal(reply, &data)
}

// activate gives the fixture's keeper to the contract.
func (f *fixture) activate(t *testing.T, vm *wasmvm.VM, checksum wasmvm.Checksum) {
	f.host = &vmHost{vm: vm, checksum: checksum, key: f.key, k: f.rec.k, gas: map[string][]uint64{}}
	f.rec.k.BindContract(f.host, f.key, func(ctx sdk.Context, raw json.RawMessage) error {
		var hook obj
		if err := json.Unmarshal(raw, &hook); err != nil {
			return err
		}
		f.rec.add(ctx, obj{"hook": hook})
		return nil
	})
	params := []byte(`{"params":{"unbonding_time":"1","max_validators":1,"max_entries":1,` +
		`"historical_entries":0,"bond_denom":"unibi","min_commission_rate":"0"}}`)
	_, _, err := vm.Instantiate(checksum, wasmtypes.NewEnv(f.ctx, contract), wasmtypes.NewInfo(contract, nil), params,
		wasmtypes.NewStoreAdapter(f.host.store(f.ctx)), wasmvm.GoAPI{}, f.host,
		vmGasMeter{sdk.NewInfiniteGasMeter()}, vmGasLimit, deserCost)
	require.NoError(t, err)
}

// TestContractInVM makes the same random calls to the native module and to the
// contract behind the module's adapter, and compares everything recorded.
// STAKING_WASM is the path of the optimized contract.
func TestContractInVM(t *testing.T) {
	path := os.Getenv("STAKING_WASM")
	if path == "" {
		t.Skip("STAKING_WASM is not set")
	}
	code, err := os.ReadFile(path)
	require.NoError(t, err)
	vm, err := wasmvm.NewVM(t.TempDir(), "iterator,staking,stargate", 32, false, 100)
	require.NoError(t, err)
	defer vm.Cleanup()
	checksum, err := vm.StoreCode(code)
	require.NoError(t, err)

	gas := map[string][]uint64{}
	for seed := range int64(6) {
		native, wasm := newFixture(t, seed), newFixture(t, seed)
		wasm.activate(t, vm, checksum)
		native.run(1500)
		wasm.run(1500)
		for i := range native.out {
			want, err := json.Marshal(native.out[i])
			require.NoError(t, err)
			got, err := json.Marshal(wasm.out[i])
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(got), "seed %d step %d", seed, i)
		}
		for name, used := range wasm.host.gas {
			gas[name] = append(gas[name], used...)
		}
	}
	for name, used := range gas {
		slices.Sort(used)
		t.Logf("%-28s %5d calls, SDK gas median %7d, max %7d", name, len(used), used[len(used)/2], used[len(used)-1])
	}
}
