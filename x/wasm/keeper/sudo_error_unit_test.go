package keeper

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmtesting"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func TestSudoWithErrorCause(t *testing.T) {
	mock := wasmtesting.MockWasmEngine{}
	wasmtesting.MakeInstantiable(&mock)
	ctx, keepers := CreateTestInput(t, false, AvailableCapabilities, WithWasmEngine(&mock))
	example := SeedNewContractInstance(t, ctx, keepers, &mock)
	contractErr := &wvm.ContractError{Message: "selection rejected"}
	engineErr := errors.New("node-local engine failure")
	var returned error
	mock.SudoFn = func(wasmvm.Checksum, wvm.Env, []byte, wasmvm.KVStore,
		wasmvm.GoAPI, wasmvm.Querier, wasmvm.GasMeter, uint64,
		wvm.UFraction,
	) (*wvm.Response, uint64, error) {
		return nil, 0, returned
	}

	t.Run("contract rejection preserves its type", func(t *testing.T) {
		returned = contractErr
		_, err := keepers.WasmKeeper.SudoWithErrorCause(ctx, example.Contract, []byte(`{}`))
		require.ErrorIs(t, err, contractErr)
		var typed *wvm.ContractError
		require.ErrorAs(t, err, &typed)
	})
	t.Run("engine fault is not classified as a contract rejection", func(t *testing.T) {
		returned = engineErr
		_, err := keepers.WasmKeeper.SudoWithErrorCause(ctx, example.Contract, []byte(`{}`))
		require.ErrorIs(t, err, engineErr)
		var typed *wvm.ContractError
		require.NotErrorAs(t, err, &typed)
	})
	t.Run("existing sudo retains its SDK error", func(t *testing.T) {
		returned = contractErr
		_, err := keepers.WasmKeeper.Sudo(ctx, example.Contract, []byte(`{}`))
		require.ErrorIs(t, err, types.ErrExecuteFailed)
		require.Equal(t, "selection rejected: execute wasm contract failed", err.Error())
	})
}

type testBlockHookRegistry sdk.AccAddress

func (registry testBlockHookRegistry) GetWasmBlockHooksContract(sdk.Context) (sdk.AccAddress, bool) {
	return sdk.AccAddress(registry), true
}

func TestScheduledWasmHookRetainsJSONFormat(t *testing.T) {
	mock := wasmtesting.MockWasmEngine{}
	wasmtesting.MakeInstantiable(&mock)
	ctx, keepers := CreateTestInput(t, false, AvailableCapabilities, WithWasmEngine(&mock))
	example := SeedNewContractInstance(t, ctx, keepers, &mock)
	k := keepers.WasmKeeper
	k.wasmBlockHooksContractSource = testBlockHookRegistry(example.Contract)
	k.strictContractJSON = func(ctx sdk.Context) bool { return ctx.BlockHeight() >= 100 }

	payload := json.RawMessage(`{"update":{"labels":{"status":"old","status":"new"}}}`)
	plan, err := json.Marshal([]WasmSudoMsgCall{{ContractAddr: example.Contract.String(), Msg: payload}})
	require.NoError(t, err)
	mock.QueryFn = func(wasmvm.Checksum, wvm.Env, []byte, wasmvm.KVStore, wasmvm.GoAPI,
		wasmvm.Querier, wasmvm.GasMeter, uint64, wvm.UFraction,
	) ([]byte, uint64, error) {
		return plan, 0, nil
	}
	var received [][]byte
	mock.SudoFn = func(_ wasmvm.Checksum, _ wvm.Env, msg []byte, _ wasmvm.KVStore, _ wasmvm.GoAPI,
		_ wasmvm.Querier, _ wasmvm.GasMeter, _ uint64, _ wvm.UFraction,
	) (*wvm.Response, uint64, error) {
		received = append(received, bytes.Clone(msg))
		return &wvm.Response{}, 0, nil
	}
	k.BeginBlockWasmHooks(ctx.WithBlockHeight(99))
	k.BeginBlockWasmHooks(ctx.WithBlockHeight(100))
	require.Equal(t, [][]byte{payload, payload}, received)

	_, err = k.Sudo(ctx.WithBlockHeight(100), example.Contract, payload)
	require.ErrorIs(t, err, types.ErrInvalid)
}
