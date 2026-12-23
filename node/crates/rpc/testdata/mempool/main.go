// Command mempool sends transactions to the RPC handlers of a node with a small
// mempool, and writes each call and its answer on a line. Run it from the root
// of the repository:
//
//	go run ./node/crates/rpc/testdata/mempool > node/crates/rpc/testdata/mempool/recorded.jsonl
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	abcicli "github.com/NibiruChain/nibiru/v2/bft/abci/client"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/config"
	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/rpc/core"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// app is the same as `Rules` in `native_test.rs`.
type app struct{ abci.BaseApplication }

func (app) CheckTx(_ context.Context, req *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	switch {
	case bytes.HasPrefix(req.Tx, []byte("bad")):
		return &abci.ResponseCheckTx{Code: 5, Codespace: "rules", Log: "<bad>", Data: []byte("d")}, nil
	case bytes.HasPrefix(req.Tx, []byte("gas")):
		return &abci.ResponseCheckTx{GasWanted: 99}, nil
	}
	return &abci.ResponseCheckTx{GasWanted: 1}, nil
}

func main() {
	client := abcicli.NewLocalClient(nil, app{})
	check(client.Start())
	settings := config.DefaultMempoolConfig()
	settings.Size, settings.MaxTxsBytes, settings.MaxTxBytes = 4, 40, 30
	env := &core.Environment{Mempool: mempool.NewCListMempool(settings, client, 1,
		mempool.WithPreCheck(mempool.PreCheckMaxBytes(25)),
		mempool.WithPostCheck(mempool.PostCheckMaxGas(10)),
	)}
	ctx := &rpctypes.Context{}
	limit := func(n int) *int { return &n }
	for _, call := range []struct {
		method, tx string
		limit      *int
	}{
		{method: "num_unconfirmed_txs"},
		{method: "unconfirmed_txs"},
		{method: "broadcast_tx_sync", tx: "a=1"},
		{method: "broadcast_tx_sync", tx: "a=1"},
		{method: "broadcast_tx_async", tx: "b=2"},
		{method: "broadcast_tx_async", tx: "b=2"},
		{method: "broadcast_tx_sync", tx: "bad"},
		{method: "broadcast_tx_async", tx: "bad"},
		{method: "broadcast_tx_async", tx: "gas"},
		{method: "broadcast_tx_sync", tx: strings.Repeat("x", 31)},
		{method: "broadcast_tx_async", tx: strings.Repeat("x", 24)},
		{method: "broadcast_tx_sync", tx: "c=3"},
		{method: "unconfirmed_txs", limit: limit(1)},
		{method: "unconfirmed_txs", limit: limit(2)},
		{method: "unconfirmed_txs", limit: limit(0)},
		{method: "num_unconfirmed_txs"},
		// Too many bytes in all, and then too many transactions.
		{method: "broadcast_tx_sync", tx: strings.Repeat("x", 32)},
		{method: "broadcast_tx_sync", tx: strings.Repeat("x", 23)},
		{method: "broadcast_tx_async", tx: "d=4"},
		{method: "unconfirmed_txs"},
	} {
		var result any
		var err error
		switch call.method {
		case "broadcast_tx_sync":
			result, err = env.BroadcastTxSync(ctx, types.Tx(call.tx))
		case "broadcast_tx_async":
			result, err = env.BroadcastTxAsync(ctx, types.Tx(call.tx))
		case "unconfirmed_txs":
			result, err = env.UnconfirmedTxs(ctx, call.limit)
		case "num_unconfirmed_txs":
			result, err = env.NumUnconfirmedTxs(ctx)
		}
		line := struct {
			Method string `json:"method"`
			Tx     string `json:"tx,omitempty"`
			Limit  *int   `json:"limit,omitempty"`
			Result string `json:"result,omitempty"`
			Error  string `json:"error,omitempty"`
		}{Method: call.method, Tx: call.tx, Limit: call.limit}
		if err != nil {
			line.Error = err.Error()
		} else {
			out, err := cmtjson.Marshal(result)
			check(err)
			line.Result = string(out)
		}
		out, err := json.Marshal(line)
		check(err)
		fmt.Println(string(out))
	}
}
