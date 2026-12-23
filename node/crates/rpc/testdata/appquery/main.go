// Command appquery records `abci_query` calls with gRPC paths, as CosmJS sends
// them, and what a Go node answers. The Nibiru app answers the queries, and a
// key-value store makes the blocks. Run it from the root of the repository:
//
//	go run ./node/crates/rpc/testdata/appquery > node/crates/rpc/testdata/appquery/recorded.jsonl
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	rpctest "github.com/NibiruChain/nibiru/v2/bft/rpc/test"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	clienttx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	txtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

type queries struct {
	*kvstore.Application
	nibiru *app.NibiruApp
}

func (q queries) Query(_ context.Context, req *abci.RequestQuery) (*abci.ResponseQuery, error) {
	res := q.nibiru.Query(*req)
	return &res, nil
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func main() {
	nibiru, _ := testapp.NewNibiruTestApp(app.GenesisState{})
	nibiru.RegisterTxService(client.Context{}.
		WithTxConfig(nibiru.GetTxConfig()).
		WithInterfaceRegistry(nibiru.InterfaceRegistry()))
	from := sdk.AccAddress(bytes.Repeat([]byte{1}, 20))
	to := sdk.AccAddress(bytes.Repeat([]byte{2}, 20))
	coins := sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000_000))
	check(testapp.FundAccount(nibiru.BankKeeper, testapp.NewContext(nibiru), from, coins))
	_, err := nibiru.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{Height: 1, Time: time.Now()})
	check(err)
	nibiru.Commit()

	factory := clienttx.Factory{}.WithTxConfig(nibiru.GetTxConfig()).WithGas(300_000).WithChainID("recorded")
	tx, err := factory.BuildSimTx(banktypes.NewMsgSend(from, to, sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 5))))
	check(err)
	calls := []struct {
		path string
		data codec.ProtoMarshaler
	}{
		{"/cosmos.tx.v1beta1.Service/Simulate", &txtypes.SimulateRequest{TxBytes: tx}},
		{"/cosmos.tx.v1beta1.Service/Simulate", &txtypes.SimulateRequest{}},
		{"/cosmos.bank.v1beta1.Query/Balance", &banktypes.QueryBalanceRequest{
			Address: from.String(), Denom: appconst.DENOM_UNIBI,
		}},
		{"/cosmos.bank.v1beta1.Query/Nothing", &banktypes.QueryParamsRequest{}},
	}

	node := rpctest.StartTendermint(
		queries{kvstore.NewInMemoryApplication(), nibiru}, rpctest.SuppressStdout,
	)
	defer rpctest.StopTendermint(node)
	url := strings.Replace(rpctest.GetConfig().RPC.ListenAddress, "tcp", "http", 1)
	out := json.NewEncoder(os.Stdout)
	out.SetEscapeHTML(false)
	for i, call := range calls {
		data, err := call.data.Marshal()
		check(err)
		request, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": i, "method": "abci_query",
			"params": map[string]any{"path": call.path, "data": hex.EncodeToString(data), "prove": false},
		})
		check(err)
		response, err := http.Post(url, "application/json", bytes.NewReader(request))
		check(err)
		body, err := io.ReadAll(response.Body)
		check(err)
		response.Body.Close()
		check(out.Encode(map[string]string{"request": string(request), "response": string(body)}))
	}
}
