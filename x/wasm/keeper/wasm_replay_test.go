//go:build wasmbench && cgo && !nolink_libwasmvm

package keeper_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtestdata "github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func replaySnapshot(chain *app.NibiruApp, querier wasmvm.Querier, address string) (wvm.Iterator, int) {
	ctx := querier.(wasmkeeper.QueryHandler).Ctx
	key := chain.GetKey(wasmtypes.StoreKey)
	namespace := wasmtypes.GetContractStorePrefix(sdk.MustAccAddressFromBech32(address))
	store := prefix.NewStore(ctx.MultiStore().GetKVStore(key), namespace)
	return store.Iterator(nil, nil), len(namespace)
}

func TestWasmReplayTrace(t *testing.T) {
	trace := &wasmbench.Trace{}
	previous := app.WasmEngineDecorator
	t.Cleanup(func() { app.WasmEngineDecorator = previous })
	app.WasmEngineDecorator = func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
		t.Cleanup(engine.Cleanup)
		return trace.Wrap(engine)
	}
	chain, ctx, owner, _ := setupWasmBlockHooksTester(t)
	trace.Snapshot = func(q wasmvm.Querier, address string) (wvm.Iterator, int) {
		return replaySnapshot(chain, q, address)
	}
	storeReflect := wasmtypes.MsgStoreCodeFixture(func(m *wasmtypes.MsgStoreCode) {
		m.Sender, m.WASMByteCode = owner.String(), wasmtestdata.ReflectContractWasm
	})
	result, err := chain.MsgServiceRouter().Handler(storeReflect)(ctx, storeReflect)
	require.NoError(t, err)
	var stored wasmtypes.MsgStoreCodeResponse
	require.NoError(t, chain.AppCodec().Unmarshal(result.Data, &stored))

	trace.Active = true
	contract := instantiatePulseArtifact(t, chain, ctx, owner, stored.CodeID, json.RawMessage(`{}`))
	query, err := json.Marshal(wasmtestdata.ReflectQueryMsg{Chain: &wasmtestdata.ChainQuery{Request: &wvm.QueryRequest{
		Wasm: &wvm.WasmQuery{Smart: &wvm.SmartQuery{ContractAddr: contract.String(), Msg: []byte(`{"owner":{}}`)}},
	}}})
	require.NoError(t, err)
	_, err = chain.WasmKeeper.QuerySmart(ctx, contract, query)
	require.NoError(t, err)
	trace.Active = false

	var output bytes.Buffer
	dir := os.Getenv("WASM_REPLAY_FIXTURE")
	if dir == "" {
		dir = t.TempDir()
	}
	require.NoError(t, trace.Write(&output, filepath.Join(dir, "wasm")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "trace.jsonl"), output.Bytes(), 0o644))
	decoder := json.NewDecoder(&output)
	type fixtureCall struct {
		ID      int
		Parent  *int
		Entry   string
		Storage [][2][]byte
		Queries []struct{ Child *int }
	}
	var records []fixtureCall
	for decoder.More() {
		var row fixtureCall
		require.NoError(t, decoder.Decode(&row))
		records = append(records, row)
	}
	require.Len(t, records, 3)
	require.Equal(t, "instantiate", records[0].Entry)
	require.Empty(t, records[0].Storage)
	require.Equal(t, "query", records[1].Entry)
	require.NotEmpty(t, records[1].Storage)
	require.Len(t, records[1].Queries, 1)
	require.NotNil(t, records[1].Queries[0].Child)
	require.Equal(t, 2, *records[1].Queries[0].Child)
	require.NotNil(t, records[2].Parent)
	require.Equal(t, 1, *records[2].Parent)
}
