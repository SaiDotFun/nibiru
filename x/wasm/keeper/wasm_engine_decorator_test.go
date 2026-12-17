//go:build wasmbench

package keeper_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtestdata "github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

type countEntryPoints map[string]int

func (counts countEntryPoints) Before(call wasmbench.Call, callbacks wasmbench.Callbacks) (wasmbench.Callbacks, func(any, uint64, error)) {
	counts[call.EntryPoint]++
	return callbacks, nil
}

func TestWasmEngineDecorator(t *testing.T) {
	counts := make(countEntryPoints)
	previous := app.WasmEngineDecorator
	t.Cleanup(func() { app.WasmEngineDecorator = previous })
	app.WasmEngineDecorator = func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
		t.Cleanup(engine.Cleanup)
		return wasmbench.WrapEngine(engine, counts)
	}
	chain, ctx, owner, testerCode := setupWasmBlockHooksTester(t)
	target := instantiateWasmBlockHooksTester(t, chain, ctx, owner, testerCode)
	msg := wasmtypes.MsgStoreCodeFixture(func(m *wasmtypes.MsgStoreCode) {
		m.Sender, m.WASMByteCode = owner.String(), wasmtestdata.ReflectContractWasm
	})
	result, err := chain.MsgServiceRouter().Handler(msg)(ctx, msg)
	require.NoError(t, err)
	var stored wasmtypes.MsgStoreCodeResponse
	require.NoError(t, chain.AppCodec().Unmarshal(result.Data, &stored))
	reflect := instantiatePulseArtifact(t, chain, ctx, owner, stored.CodeID, json.RawMessage(`{}`))

	clear(counts)
	_, err = chain.WasmKeeper.Sudo(ctx, target, []byte(`{"increment":{"by":7}}`))
	require.NoError(t, err)

	// A bank submessage with ReplyAlways dispatches a real VM reply.
	coin := sdk.NewInt64Coin("unibi", 1)
	require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, owner, sdk.NewCoins(coin)))
	executePulseArtifact(t, chain, ctx, owner, reflect, wasmtestdata.ReflectHandleMsg{
		ReflectSubMsg: &wasmtestdata.ReflectSubPayload{Msgs: []wvm.SubMsg{{
			ID: 1, ReplyOn: wvm.ReplyAlways, Msg: wvm.CosmosMsg{
				Bank: &wvm.BankMsg{Send: &wvm.SendMsg{ToAddress: owner.String(), Amount: []wvm.Coin{{Denom: "unibi", Amount: "1"}}}},
			},
		}}},
	}, coin)

	query, err := json.Marshal(wasmtestdata.ReflectQueryMsg{Chain: &wasmtestdata.ChainQuery{Request: &wvm.QueryRequest{
		Wasm: &wvm.WasmQuery{Smart: &wvm.SmartQuery{ContractAddr: reflect.String(), Msg: []byte(`{"owner":{}}`)}},
	}}})
	require.NoError(t, err)
	_, err = chain.WasmKeeper.QuerySmart(ctx, reflect, query)
	require.NoError(t, err)

	require.Equal(t, countEntryPoints{"execute": 1, "sudo": 1, "reply": 1, "query": 2}, counts)
}
