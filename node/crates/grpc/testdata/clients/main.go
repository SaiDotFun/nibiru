// Command clients makes the gRPC calls of sai-keeper and Heart Monitor, with
// the same client code, and prints one JSON line for each. `clients.py` runs it
// on two nodes and compares.
//
//	clients address
//	clients GRPC_ADDRESS CONTRACT.wasm RECIPIENT VALIDATOR FUNTOKEN_DENOM
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/cosmos/gogoproto/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/grpc/tmservice"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	txtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx/signing"
	authsigning "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/signing"
	auth "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	gov "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	staking "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	chainID      = "nibiru-localnet-0"
	label        = "clients counter"
	heightHeader = "x-cosmos-block-height"
)

var (
	key      = secp256k1.GenPrivKeyFromSecret([]byte("clients")) // throwaway
	encoding = app.MakeEncodingConfig()
	ctx      = context.Background()
)

type node struct {
	auth  auth.QueryClient
	bank  bank.QueryClient
	wasm  wasm.QueryClient
	tx    txtypes.ServiceClient
	block tmservice.ServiceClient
}

func show(name string, value any, err error) {
	line := map[string]any{"name": name}
	if message, ok := value.(proto.Message); ok && err == nil {
		var text []byte
		text, err = encoding.Codec.MarshalJSON(message)
		value = json.RawMessage(text)
	}
	if err != nil {
		line["error"] = err.Error()
	} else {
		line["shown"] = value
	}
	text, err := json.Marshal(line)
	check(err)
	fmt.Println(string(text))
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func (n *node) account(address string) (auth.AccountI, error) {
	response, err := n.auth.Account(ctx, &auth.QueryAccountRequest{Address: address})
	if err != nil {
		return nil, err
	}
	var account auth.AccountI
	return account, encoding.InterfaceRegistry.UnpackAny(response.Account, &account)
}

func (n *node) signed(msg sdk.Msg, gas uint64) ([]byte, error) {
	account, err := n.account(sdk.AccAddress(key.PubKey().Address()).String())
	if err != nil {
		return nil, err
	}
	builder := encoding.TxConfig.NewTxBuilder()
	check(builder.SetMsgs(msg))
	builder.SetGasLimit(gas)
	builder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin("unibi", int64(gas)/10)))
	mode := signing.SignMode_SIGN_MODE_DIRECT
	signature := signing.SignatureV2{
		PubKey:   key.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: mode},
		Sequence: account.GetSequence(),
	}
	// The signature covers the signer's public key and sequence.
	check(builder.SetSignatures(signature))
	signature, err = tx.SignWithPrivKey(mode, authsigning.SignerData{
		ChainID:       chainID,
		AccountNumber: account.GetAccountNumber(),
		Sequence:      account.GetSequence(),
	}, builder, key, encoding.TxConfig, account.GetSequence())
	check(err)
	check(builder.SetSignatures(signature))
	return encoding.TxConfig.TxEncoder()(builder.GetTx())
}

// send does what sai-keeper does: simulate, sign with that gas, broadcast, and
// look for the result by hash.
func (n *node) send(name string, msg sdk.Msg) string {
	bytes, err := n.signed(msg, 100_000_000)
	if err != nil {
		show(name+", sign", nil, err)
		return ""
	}
	simulated, err := n.tx.Simulate(ctx, &txtypes.SimulateRequest{TxBytes: bytes})
	// Go's answer while it commits a block. sai-keeper asks again.
	for delay := 25 * time.Millisecond; status.Code(err) == codes.Aborted && delay <= 200*time.Millisecond; delay *= 2 {
		time.Sleep(delay)
		simulated, err = n.tx.Simulate(ctx, &txtypes.SimulateRequest{TxBytes: bytes})
	}
	if err != nil {
		show(name+", simulate", nil, err)
		return ""
	}
	show(name+", simulate", simulated, nil)
	bytes, err = n.signed(msg, simulated.GasInfo.GasUsed*3/2)
	check(err)
	hash := fmt.Sprintf("%X", sha256.Sum256(bytes))
	before, err := n.block.GetLatestBlock(ctx, &tmservice.GetLatestBlockRequest{})
	check(err)
	sent, err := n.tx.BroadcastTx(ctx, &txtypes.BroadcastTxRequest{
		TxBytes: bytes, Mode: txtypes.BroadcastMode_BROADCAST_MODE_SYNC,
	})
	show(name+", broadcast", sent, err)
	if err != nil || sent.TxResponse.Code != 0 {
		return hash
	}
	// Three blocks later the transaction is in one, also without an index.
	for {
		block, err := n.block.GetLatestBlock(ctx, &tmservice.GetLatestBlockRequest{})
		check(err)
		if block.SdkBlock.Header.Height >= before.SdkBlock.Header.Height+3 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	found, err := n.tx.GetTx(ctx, &txtypes.GetTxRequest{Hash: hash})
	show(name+", GetTx", found, err)
	return hash
}

// contract finds the address without the transaction's result.
func (n *node) contract(code uint64) string {
	for instance := uint64(1); instance < 40; instance++ {
		address := wasmkeeper.BuildContractAddressClassic(code, instance).String()
		info, err := n.wasm.ContractInfo(ctx, &wasm.QueryContractInfoRequest{Address: address})
		if err == nil && info.Label == label {
			return address
		}
	}
	return ""
}

func main() {
	sender := sdk.AccAddress(key.PubKey().Address()).String()
	if os.Args[1] == "address" {
		fmt.Println(sender)
		return
	}
	target, file, recipient, validator := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	check(err)
	n := node{
		auth: auth.NewQueryClient(conn), bank: bank.NewQueryClient(conn),
		wasm: wasm.NewQueryClient(conn), tx: txtypes.NewServiceClient(conn),
		block: tmservice.NewServiceClient(conn),
	}

	syncing, err := n.block.GetSyncing(ctx, &tmservice.GetSyncingRequest{})
	show("GetSyncing", syncing, err)
	account, err := n.auth.Account(ctx, &auth.QueryAccountRequest{Address: sender})
	show("Account", account, err)
	_, err = n.account(sdk.AccAddress(make([]byte, 20)).String())
	show("Account, a new address", nil, err)

	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 9))
	hash := n.send("send", &bank.MsgSend{FromAddress: sender, ToAddress: recipient, Amount: coins})
	code, err := os.ReadFile(file)
	check(err)
	n.send("store", &wasm.MsgStoreCode{Sender: sender, WASMByteCode: code})
	stored, err := n.wasm.Codes(ctx, &wasm.QueryCodesRequest{Pagination: &query.PageRequest{Limit: 100}})
	show("Codes", stored, err)
	contract := ""
	if err == nil && len(stored.CodeInfos) > 0 {
		id := stored.CodeInfos[len(stored.CodeInfos)-1].CodeID
		n.send("instantiate", &wasm.MsgInstantiateContract{
			Sender: sender, CodeID: id, Label: label, Msg: []byte(`{"count": 7}`),
		})
		contract = n.contract(id)
	}
	if contract == "" {
		show("contract", nil, errors.New("it is not on the chain"))
	} else {
		n.send("execute", &wasm.MsgExecuteContract{
			Sender: sender, Contract: contract, Msg: []byte(`{"increment": {}}`),
		})
		info, err := n.wasm.ContractInfo(ctx, &wasm.QueryContractInfoRequest{Address: contract})
		show("ContractInfo", info, err)
		smart := &wasm.QuerySmartContractStateRequest{Address: contract, QueryData: []byte(`{"count": {}}`)}
		count, err := n.wasm.SmartContractState(ctx, smart)
		show("SmartContractState", count, err)
		smart.QueryData = []byte(`{"unknown": {}}`)
		count, err = n.wasm.SmartContractState(ctx, smart)
		show("SmartContractState, an unknown query", count, err)
		page := &query.PageRequest{Limit: 1}
		state, err := n.wasm.AllContractState(ctx, &wasm.QueryAllContractStateRequest{Address: contract, Pagination: page})
		show("AllContractState", state, err)
		if err == nil && len(state.Models) > 0 {
			raw, err := n.wasm.RawContractState(ctx, &wasm.QueryRawContractStateRequest{Address: contract, QueryData: state.Models[0].Key})
			show("RawContractState", raw, err)
		}
		n.pinned(contract)
	}
	n.send("delegate", &staking.MsgDelegate{
		DelegatorAddress: sender, ValidatorAddress: validator, Amount: sdk.NewInt64Coin("unibi", 1_000_000),
	})
	n.send("undelegate", &staking.MsgUndelegate{
		DelegatorAddress: sender, ValidatorAddress: validator, Amount: sdk.NewInt64Coin("unibi", 400_000),
	})
	n.blocks()
	n.modules(conn, sender, recipient, validator)

	missing, err := n.tx.GetTx(ctx, &txtypes.GetTxRequest{Hash: fmt.Sprintf("%064d", 0)})
	show("GetTx, an unknown hash", missing, err)
	unsent, err := n.signed(&bank.MsgSend{FromAddress: sender, ToAddress: recipient, Amount: coins}, 200_000)
	check(err)
	show("for REST", map[string]any{"hash": hash, "contract": contract, "tx": unsent}, nil)
}

// pinned reads a contract at an earlier block, and the height it was read at.
func (n *node) pinned(contract string) {
	latest, err := n.block.GetLatestBlock(ctx, &tmservice.GetLatestBlockRequest{})
	check(err)
	height := strconv.FormatInt(latest.SdkBlock.Header.Height-1, 10)
	var header metadata.MD
	count, err := n.wasm.SmartContractState(
		metadata.AppendToOutgoingContext(ctx, heightHeader, height),
		&wasm.QuerySmartContractStateRequest{Address: contract, QueryData: []byte(`{"count": {}}`)},
		grpc.Header(&header),
	)
	show("SmartContractState, at a height", count, err)
	served := header.Get(heightHeader)
	show("the height it was read at", len(served) == 1 && served[0] == height, nil)
}

func (n *node) blocks() {
	latest, err := n.block.GetLatestBlock(ctx, &tmservice.GetLatestBlockRequest{})
	if err != nil {
		show("GetLatestBlock", nil, err)
		return
	}
	header := latest.SdkBlock.Header
	fresh := time.Since(header.Time) < 10*time.Second
	show("GetLatestBlock", []any{header.ChainID, header.Height > 1, fresh, len(latest.BlockId.Hash)}, nil)
	block, err := n.block.GetBlockByHeight(ctx, &tmservice.GetBlockByHeightRequest{Height: header.Height})
	if err != nil {
		show("GetBlockByHeight", nil, err)
		return
	}
	show("GetBlockByHeight", []any{
		block.SdkBlock.Header.Height == header.Height,
		string(block.BlockId.Hash) == string(latest.BlockId.Hash),
		block.SdkBlock.Header.ProposerAddress, len(block.SdkBlock.LastCommit.Signatures),
	}, nil)
	_, err = n.block.GetBlockByHeight(ctx, &tmservice.GetBlockByHeightRequest{Height: 1_000_000})
	show("GetBlockByHeight, in the future", nil, err)
}

func (n *node) modules(conn *grpc.ClientConn, sender, recipient, validator string) {
	page := &query.PageRequest{Limit: 100}
	balance, err := n.bank.Balance(ctx, &bank.QueryBalanceRequest{Address: recipient, Denom: "unibi"})
	show("Balance", balance, err)
	all, err := n.bank.AllBalances(ctx, &bank.QueryAllBalancesRequest{Address: recipient})
	show("AllBalances", all, err)
	metadata, err := n.bank.DenomsMetadata(ctx, &bank.QueryDenomsMetadataRequest{})
	show("DenomsMetadata", metadata, err)

	stake := staking.NewQueryClient(conn)
	pool, err := stake.Pool(ctx, &staking.QueryPoolRequest{})
	show("Pool", pool, err)
	validators, err := stake.Validators(ctx, &staking.QueryValidatorsRequest{Pagination: page})
	show("Validators", validators, err)
	delegations, err := stake.ValidatorDelegations(ctx, &staking.QueryValidatorDelegationsRequest{ValidatorAddr: validator, Pagination: page})
	show("ValidatorDelegations", delegations, err)
	own, err := stake.DelegatorDelegations(ctx, &staking.QueryDelegatorDelegationsRequest{DelegatorAddr: sender, Pagination: page})
	show("DelegatorDelegations", own, err)
	unbonding, err := stake.ValidatorUnbondingDelegations(ctx, &staking.QueryValidatorUnbondingDelegationsRequest{ValidatorAddr: validator, Pagination: page})
	show("ValidatorUnbondingDelegations", unbonding, err)
	ownUnbonding, err := stake.DelegatorUnbondingDelegations(ctx, &staking.QueryDelegatorUnbondingDelegationsRequest{DelegatorAddr: sender, Pagination: page})
	show("DelegatorUnbondingDelegations", ownUnbonding, err)
	moved, err := stake.Redelegations(ctx, &staking.QueryRedelegationsRequest{SrcValidatorAddr: validator, Pagination: page})
	show("Redelegations, of a validator", moved, err)
	moved, err = stake.Redelegations(ctx, &staking.QueryRedelegationsRequest{DelegatorAddr: sender, Pagination: page})
	show("Redelegations, of a delegator", moved, err)

	proposals, err := gov.NewQueryClient(conn).Proposals(ctx, &gov.QueryProposalsRequest{Pagination: page})
	show("Proposals", proposals, err)
	params, err := mint.NewQueryClient(conn).Params(ctx, &mint.QueryParamsRequest{})
	show("inflation Params", params, err)
	period, err := mint.NewQueryClient(conn).Period(ctx, &mint.QueryPeriodRequest{})
	show("inflation Period", period, err)
	actors, err := sudo.NewQueryClient(conn).QueryZeroGasActors(ctx, &sudo.QueryZeroGasActorsRequest{})
	show("QueryZeroGasActors", actors, err)
	mapping, err := evm.NewQueryClient(conn).FunTokenMapping(ctx, &evm.QueryFunTokenMappingRequest{Token: "uusdc"})
	show("FunTokenMapping, a coin without one", mapping, err)
	mapping, err = evm.NewQueryClient(conn).FunTokenMapping(ctx, &evm.QueryFunTokenMappingRequest{Token: os.Args[5]})
	show("FunTokenMapping", mapping, err)
}
