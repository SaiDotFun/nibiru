package main

import (
	"reflect"
	"testing"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	bfttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
)

func TestCountCoverage(t *testing.T) {
	wasm := &codectypes.Any{TypeUrl: "/cosmwasm.wasm.v1.MsgExecuteContract"}
	exec := &authz.MsgExec{Msgs: []*codectypes.Any{wasm}}
	execBytes, err := exec.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	wrapped := &codectypes.Any{TypeUrl: "/cosmos.authz.v1beta1.MsgExec", Value: execBytes}
	evm := &codectypes.Any{TypeUrl: "/eth.evm.v1.MsgEthereumTx"}

	packed := func(msg *codectypes.Any) bfttypes.Tx {
		t.Helper()
		body := tx.TxBody{Messages: []*codectypes.Any{msg}}
		bodyBytes, err := body.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		raw := tx.TxRaw{BodyBytes: bodyBytes}
		wire, err := raw.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}

	withContract := func(kind string) abci.Event {
		return abci.Event{Type: kind, Attributes: []abci.EventAttribute{{Key: "_contract_address", Value: "nibi1contract"}}}
	}

	txs := bfttypes.Txs{packed(wrapped), packed(wasm), packed(evm), packed(evm), {0xff}}
	result := &ctypes.ResultBlockResults{
		TxsResults: []*abci.ExecTxResult{
			{Code: 11, Codespace: "sdk"},
			{Code: 5, Codespace: "wasm", Log: "contract ran out of gas"},
			{Events: []abci.Event{withContract("execute")}},
			{Code: 11, Codespace: "sdk"},
			{},
		},
		FinalizeBlockEvents: []abci.Event{withContract("migrate")},
	}
	want := coverage{
		Txs: 5, WasmTxs: 3, FailedWasmTxs: 2, OutOfGasWasmTxs: 1, WasmOutOfGasLogTxs: 1,
		WasmTxsWithEvents: 1, WasmMigrationEvents: 1, UndecodableTxBodies: 1,
		WasmContracts: []string{"nibi1contract"},
	}
	if got := countCoverage(txs, result); !reflect.DeepEqual(got, want) {
		t.Fatalf("coverage = %+v, want %+v", got, want)
	}
}
