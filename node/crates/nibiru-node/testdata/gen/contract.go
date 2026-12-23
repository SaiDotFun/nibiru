package main

import (
	"encoding/json"
	"fmt"

	sdkioerrors "cosmossdk.io/errors"

	"github.com/NibiruChain/nibiru/v2/app/wasmext"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	paging "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	staking "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

// contractQuery is a query as a contract sends it, and what it gets back.
type contractQuery struct {
	Request json.RawMessage `json:"request"`
	Answer  string          `json:"answer,omitempty"`
	// What a contract sees of a failure, or "panic".
	Error string `json:"error,omitempty"`
	Gas   uint64 `json:"gas"`
}

// contractQueries asks the handlers that the app gives its Wasm keeper.
func contractQueries(c *testapp.HashChain) (out []contractQuery) {
	plugins := wasmkeeper.BankQuerier(c.App.BankKeeper)
	stargate := wasmkeeper.AcceptListStargateQuerier(
		wasmext.WasmAcceptedStargateQueries(), c.App.GRPCQueryRouter(), c.App.AppCodec())
	ask := func(req wvm.QueryRequest) {
		ctx, _ := c.Ctx().WithGasMeter(sdk.NewGasMeter(1_000_000)).CacheContext()
		q := contractQuery{Request: must(json.Marshal(req))}
		func() {
			defer func() {
				if r := recover(); r != nil {
					q.Error = "panic"
				}
			}()
			var answer []byte
			var err error
			if req.Bank != nil {
				answer, err = plugins(ctx, req.Bank)
			} else {
				answer, err = stargate(ctx, req.Stargate)
			}
			q.Answer = string(answer)
			if system := wvm.ToSystemError(err); err != nil && system != nil {
				q.Error = string(must(json.Marshal(system)))
			} else if err != nil {
				codespace, code, _ := sdkioerrors.ABCIInfo(err, false)
				q.Error = fmt.Sprintf("codespace: %s, code: %d", codespace, code)
			}
		}()
		q.Gas = ctx.GasMeter().GasConsumed()
		out = append(out, q)
	}
	grpc := func(path string, msg codec.ProtoMarshaler) {
		ask(wvm.QueryRequest{Stargate: &wvm.StargateQuery{Path: path, Data: must(msg.Marshal())}})
	}
	const bankPath, authPath = "/cosmos.bank.v1beta1.Query/", "/cosmos.auth.v1beta1.Query/"
	a, nobody := c.Addr(0).String(), sdk.AccAddress(make([]byte, 20)).String()
	gov := authtypes.NewModuleAddress("gov").String()

	for _, of := range [][2]string{
		{a, "unibi"}, {a, "uusd"}, {nobody, "unibi"}, {a, "x"}, {a, ""}, {"nibi1nope", "unibi"},
	} {
		grpc(bankPath+"Balance", &bank.QueryBalanceRequest{Address: of[0], Denom: of[1]})
		ask(wvm.QueryRequest{Bank: &wvm.BankQuery{
			Balance: &wvm.BalanceQuery{Address: of[0], Denom: of[1]}}})
	}
	for _, denom := range []string{"unibi", "uusd", "x", ""} {
		grpc(bankPath+"SupplyOf", &bank.QuerySupplyOfRequest{Denom: denom})
		ask(wvm.QueryRequest{Bank: &wvm.BankQuery{Supply: &wvm.SupplyQuery{Denom: denom}}})
	}
	for _, address := range []string{a, nobody, gov, "", "nibi1nope"} {
		grpc(authPath+"Account", &authtypes.QueryAccountRequest{Address: address})
		grpc(bankPath+"AllBalances", &bank.QueryAllBalancesRequest{Address: address})
		ask(wvm.QueryRequest{Bank: &wvm.BankQuery{
			AllBalances: &wvm.AllBalancesQuery{Address: address}}})
	}
	for _, page := range []*paging.PageRequest{
		{Limit: 1, CountTotal: true}, {Offset: 1}, {Key: []byte("unibi")},
		{Key: []byte("unibi"), Offset: 1}, {Reverse: true},
	} {
		grpc(bankPath+"AllBalances", &bank.QueryAllBalancesRequest{Address: a, Pagination: page})
	}
	grpc(bankPath+"Params", &bank.QueryParamsRequest{})
	grpc(authPath+"Params", &authtypes.QueryParamsRequest{})
	grpc(bankPath+"DenomMetadata", &bank.QueryDenomMetadataRequest{Denom: "unibi"})
	// Not on the list.
	grpc(bankPath+"TotalSupply", &bank.QueryTotalSupplyRequest{})
	grpc("/cosmos.staking.v1beta1.Query/Params", &staking.QueryParamsRequest{})
	for _, path := range []string{bankPath + "Balance", authPath + "Account"} {
		ask(wvm.QueryRequest{Stargate: &wvm.StargateQuery{Path: path, Data: []byte{0xff}}})
	}
	return out
}
