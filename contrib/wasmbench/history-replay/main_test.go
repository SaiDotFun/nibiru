package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	rpchttp "github.com/NibiruChain/nibiru/v2/bft/rpc/client/http"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	bfttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	channeltypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/04-channel/types"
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

func TestFailedWasmIBCAcknowledgement(t *testing.T) {
	msg := channeltypes.MsgAcknowledgement{Packet: channeltypes.Packet{
		SourcePort: "wasm.nibi1contract", DestinationPort: "transfer",
	}}
	ack, err := msg.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	body := tx.TxBody{Messages: []*codectypes.Any{{
		TypeUrl: "/ibc.core.channel.v1.MsgAcknowledgement", Value: ack,
	}}}
	rawBody, err := body.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	raw := tx.TxRaw{BodyBytes: rawBody}
	wire, err := raw.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	got := countCoverage(bfttypes.Txs{wire}, &ctypes.ResultBlockResults{
		TxsResults: []*abci.ExecTxResult{{Code: 11, Codespace: "sdk"}},
	})
	if got.WasmTxs != 1 || got.FailedWasmTxs != 1 || got.OutOfGasWasmTxs != 1 || got.WasmTxsWithEvents != 0 {
		t.Fatalf("failed acknowledgement coverage = %+v", got)
	}
}

func replayBlock() (*bfttypes.Block, *bfttypes.BlockMeta, *bfttypes.BlockMeta) {
	block := bfttypes.MakeBlock(2, []bfttypes.Tx{{0x0a, 0x00}}, &bfttypes.Commit{}, nil)
	block.ChainID = "replay-test"
	block.ValidatorsHash = bytes.Repeat([]byte{1}, 32)
	current := &bfttypes.BlockMeta{
		BlockID: bfttypes.BlockID{Hash: block.Hash()}, Header: block.Header, NumTxs: 1,
	}
	successor := current.Header
	successor.Height++
	successor.LastBlockID = current.BlockID
	successor.AppHash = []byte{0xa9}
	successor.LastResultsHash = bfttypes.NewResults([]*abci.ExecTxResult{{GasUsed: 5}}).Hash()
	next := &bfttypes.BlockMeta{BlockID: bfttypes.BlockID{Hash: successor.Hash()}, Header: successor}
	return block, current, next
}

func TestVerifiedHeadersRejectsAlteredSuccessorAndChangedOverlap(t *testing.T) {
	_, current, next := replayBlock()
	metas := []*bfttypes.BlockMeta{next, current}
	if _, err := verifiedHeaders(metas, current.Header.ChainID, 2, 3, nil); err != nil {
		t.Fatal(err)
	}
	original := *next
	next.Header.AppHash = []byte{0xa8}
	if _, err := verifiedHeaders(metas, current.Header.ChainID, 2, 3, nil); err == nil {
		t.Fatal("accepted successor app hash that does not match its advertised ID")
	}
	next.BlockID.Hash = next.Header.Hash()
	if _, err := verifiedHeaders([]*bfttypes.BlockMeta{next}, current.Header.ChainID, 3, 3, &original); err == nil {
		t.Fatal("accepted a different block ID at the previous batch boundary")
	}
}

func TestCompareSavesBothResultsOnDivergence(t *testing.T) {
	for _, scenario := range []struct {
		name, errorText    string
		change             func(*ctypes.ResultBlockResults)
		matchesCommitments bool
	}{
		{"app hash", "diverged from the reference", func(r *ctypes.ResultBlockResults) {
			r.AppHash = []byte{0xff}
		}, false},
		{"results hash", "diverged from the reference", func(r *ctypes.ResultBlockResults) {
			r.TxsResults[0].GasUsed++
		}, false},
		{"peer-only event", "different transaction results or block events", func(r *ctypes.ResultBlockResults) {
			r.FinalizeBlockEvents = []abci.Event{{Type: "wasm-other-event"}}
		}, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			block, current, next := replayBlock()
			result := func() *ctypes.ResultBlockResults {
				return &ctypes.ResultBlockResults{
					Height: block.Height, AppHash: next.Header.AppHash,
					TxsResults: []*abci.ExecTxResult{{GasUsed: 5}},
				}
			}
			different := result()
			scenario.change(different)
			nodes := []node{
				{process: process{Compiler: "singlepass"}, rpc: fixtureRPC(t, block, current, result())},
				{process: process{Compiler: "cranelift"}, rpc: fixtureRPC(t, block, current, different)},
			}
			var out bytes.Buffer
			err := compare(context.Background(), json.NewEncoder(&out), record{}, nodes, current, next)
			if err == nil || !strings.Contains(err.Error(), scenario.errorText) {
				t.Fatalf("comparison error = %v", err)
			}
			dec := json.NewDecoder(&out)
			for i, match := range []bool{true, scenario.matchesCommitments} {
				var row record
				if err := dec.Decode(&row); err != nil {
					t.Fatal(err)
				}
				if row.Compiler != nodes[i].Compiler || row.Match != match || row.Difference == nil {
					t.Fatalf("missing mismatch evidence for %s: %+v", nodes[i].Compiler, row)
				}
				if scenario.matchesCommitments && !row.PeerResultsDiffer {
					t.Fatal("peer-only divergence was not recorded")
				}
			}
		})
	}
}

func fixtureRPC(t *testing.T, block *bfttypes.Block, meta *bfttypes.BlockMeta, results *ctypes.ResultBlockResults) *rpchttp.HTTP {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpctypes.RPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var value any
		switch req.Method {
		case "block":
			value = ctypes.ResultBlock{Block: block, BlockID: meta.BlockID}
		case "header":
			value = ctypes.ResultHeader{Header: &block.Header}
		case "block_results":
			value = results
		default:
			t.Errorf("unexpected RPC request %s", req.Method)
			http.Error(w, "unexpected RPC request", http.StatusBadRequest)
			return
		}
		response := rpctypes.NewRPCSuccessResponse(req.ID, value)
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	client, err := rpchttp.New(server.URL, "/websocket")
	if err != nil {
		t.Fatal(err)
	}
	return client
}
