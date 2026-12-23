package main

import (
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"strings"

	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/oracle"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

type query struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Data   string `json:"data"`
	Result string `json:"result"` // protobuf ResponseQuery
}

func ethKey(name string) (*ecdsa.PrivateKey, gethcommon.Address) {
	key := must(crypto.ToECDSA(crypto.Keccak256([]byte(name))))
	return key, crypto.PubkeyToAddress(key.PublicKey)
}

func evmBlock() {
	c := must(testapp.NewHashChain(2))
	coins := func(n int64) sdk.Coins { return sdk.NewCoins(sdk.NewInt64Coin("unibi", n)) }
	rich, richAddr := ethKey("rich")
	poor, poorAddr := ethKey("poor")
	guest, guestAddr := ethKey("guest") // has no account
	fund := func(to gethcommon.Address, n int64) sdk.Msg {
		return &bank.MsgSend{FromAddress: c.Addr(0).String(), ToAddress: sdk.AccAddress(to[:]).String(), Amount: coins(n)}
	}
	must(c.Deliver(0, fund(richAddr, 1e12), fund(poorAddr, 30_000)))
	token := crypto.CreateAddress(richAddr, 1)
	c.App.SudoKeeper.ZeroGasActors.Set(c.Ctx(), sudo.ZeroGasActors{
		AlwaysZeroGasContracts: []string{token.Hex()},
	})
	oracleAdapter(c)
	contracts := wasmkeeper.NewDefaultPermissionKeeper(&c.App.WasmKeeper)
	hackatomCode, _, err := contracts.Create(c.Ctx(), c.Addr(0), must(os.ReadFile("x/wasm/testdata/hackatom.wasm")), nil)
	if err != nil {
		panic(err)
	}
	hackatomInit := []byte(fmt.Sprintf(`{"verifier":"%s","beneficiary":"%s"}`, sdk.AccAddress(richAddr[:]), sdk.AccAddress(poorAddr[:])))
	hackatom, _, err := contracts.Instantiate(c.Ctx(), hackatomCode, c.Addr(0), nil, hackatomInit, "first", coins(100))
	if err != nil {
		panic(err)
	}
	for _, err := range []error{
		c.App.EvmKeeper.FunTokens.SafeInsert(c.Ctx(), token, "erc20/"+token.Hex(), false),
		c.App.EvmKeeper.FunTokens.SafeInsert(c.Ctx(), richAddr, "ucoin", true),
	} {
		if err != nil {
			panic(err)
		}
	}
	c.Commit() // Begins block 2.

	header := c.Ctx().BlockHeader()
	out := &file{Header: b64(must(header.Marshal())), State: dump(c)}
	txConfig := c.App.GetTxConfig()
	chainID := c.App.EvmKeeper.EthChainID(c.Ctx())
	encode := func(msg *evm.MsgEthereumTx) []byte {
		return must(txConfig.TxEncoder()(must(msg.BuildTx(txConfig.NewTxBuilder(), eth.EthBaseDenom))))
	}
	raw := func(name string, bz []byte) {
		res := c.App.DeliverTx(sdk.RequestDeliverTx{Tx: bz})
		out.Txs = append(out.Txs, tx{name, b64(bz), b64(must(res.Marshal()))})
	}
	wrap := func(key *ecdsa.PrivateKey, inner gethcore.TxData) *evm.MsgEthereumTx {
		signed := must(gethcore.SignNewTx(key, gethcore.LatestSignerForChainID(chainID), inner))
		msg := new(evm.MsgEthereumTx)
		if err := msg.FromEthereumTx(signed); err != nil {
			panic(err)
		}
		return msg
	}
	deliver := func(name string, key *ecdsa.PrivateKey, inner gethcore.TxData) []byte {
		bz := encode(wrap(key, inner))
		raw(name, bz)
		return bz
	}
	gwei := func(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e9)) }
	price := gwei(1_000) // the base fee
	legacy := func(nonce, gas uint64, to *gethcommon.Address, wei *big.Int, data []byte) gethcore.TxData {
		return &gethcore.LegacyTx{Nonce: nonce, GasPrice: price, Gas: gas, To: to, Value: wei, Data: data}
	}
	erc20 := embeds.SmartContract_TestERC20
	call := func(method string, args ...any) []byte { return must(erc20.ABI.Pack(method, args...)) }
	fresh := gethcommon.HexToAddress("0x1000000000000000000000000000000000000001")
	one := big.NewInt(1)

	sent := deliver("a transfer to a new account", rich, legacy(0, 21_000, &fresh, big.NewInt(1_234_567_890_123_456), nil))
	raw("the same bytes again", sent)
	deliver("a contract is created", rich, &gethcore.DynamicFeeTx{
		ChainID: chainID, Nonce: 1, GasFeeCap: gwei(3_000), GasTipCap: gwei(500), Gas: 3_000_000,
		Value: new(big.Int), Data: erc20.Bytecode,
	})
	deliver("a call with a log", rich, legacy(2, 100_000, &token, nil, call("transfer", guestAddr, big.NewInt(500))))
	raw("a Cosmos transaction between them", must(txConfig.TxEncoder()(must(sims.GenSignedMockTx(
		rand.New(rand.NewSource(2)), txConfig, []sdk.Msg{fund(fresh, 3)}, coins(5_000), 200_000,
		testapp.HashChainID, []uint64{0}, []uint64{1}, c.Accounts[0])))))
	deliver("a zero-gas call without an account", guest, &gethcore.LegacyTx{
		GasPrice: new(big.Int), Gas: 100_000, To: &token, Data: call("transfer", fresh, big.NewInt(200)),
	})
	deliver("an access list", rich, &gethcore.AccessListTx{
		ChainID: chainID, Nonce: 3, GasPrice: gwei(1_500), Gas: 100_000, To: &token, Value: new(big.Int),
		Data: call("approve", fresh, one), AccessList: gethcore.AccessList{{Address: token, StorageKeys: []gethcommon.Hash{{}, {31: 1}}}},
	})
	deliver("a call that reverts", rich, legacy(4, 100_000, &token, nil,
		call("transfer", fresh, new(big.Int).Lsh(one, 200))))
	deliver("a call out of gas", rich, legacy(5, 30_000, &token, nil, call("transfer", fresh, one)))
	deliver("a contract that stores its block", rich, legacy(6, 500_000, nil, big.NewInt(7), environment(true)))
	funtoken := precompile.PrecompileAddr_FunToken
	deliver("a precompile that sends coins", rich, legacy(7, 400_000, &funtoken, nil, must(
		embeds.SmartContract_FunToken.ABI.Pack("bankMsgSend", sdk.AccAddress(fresh[:]).String(), "unibi", big.NewInt(11)))))
	deliver("a precompile that fails", rich, legacy(8, 400_000, &funtoken, nil, must(
		embeds.SmartContract_FunToken.ABI.Pack("bankMsgSend", "nibi1nope", "unibi", big.NewInt(11)))))
	deliver("a transfer of all but the fee", poor, legacy(0, 21_000, &fresh, gwei(9_000_000), nil))
	deliver("a nonce too high", rich, legacy(10, 21_000, &fresh, one, nil))
	deliver("a sender that cannot pay", poor, legacy(1, 21_000, &fresh, one, nil))
	deliver("less gas than a transaction costs", rich, legacy(9, 20_000, &fresh, one, nil))
	deliver("a fee below the base fee", rich, &gethcore.LegacyTx{Nonce: 9, GasPrice: one, Gas: 21_000, To: &fresh, Value: one})

	prices := precompile.PrecompileAddr_Oracle
	rate := func(method, pair string) []byte {
		return must(embeds.SmartContract_Oracle.ABI.Pack(method, pair))
	}
	asks := []struct {
		name string
		wei  int64
		data []byte
	}{
		{"a price", 0, rate("queryExchangeRate", "unibi:uusd")},
		{"a price as Chainlink gives it", 0, rate("chainLinkLatestRoundData", "ubtc:uusd")},
		{"no pair", 0, rate("chainLinkLatestRoundData", "")},
		{"a price for wei", 1, rate("queryExchangeRate", "unibi:uusd")},
		{"no method of the oracle", 0, []byte{1, 2, 3, 4}},
	}
	// Without a contract between, the result has Go's source path in its error.
	noPrice := relay(prices, rate("queryExchangeRate", "a<b>&\"c\":uusd"))
	deliver("a contract sees why a pair has no price", rich, legacy(9, 1_000_000, nil, nil, noPrice))
	for i, a := range asks {
		deliver(a.name, rich, legacy(uint64(10+i), 1_000_000, &prices, big.NewInt(a.wei), a.data))
	}
	deliver("too little gas for a price", rich, legacy(15, 40_000, &prices, nil, asks[0].data))
	wasm := precompile.PrecompileAddr_Wasm
	ofWasm := func(method string, args ...any) []byte {
		return must(embeds.SmartContract_Wasm.ABI.Pack(method, args...))
	}
	funds := func(n int64) []precompile.WasmBankCoin {
		return []precompile.WasmBankCoin{{Denom: "unibi", Amount: big.NewInt(n)}}
	}
	verifier := ofWasm("query", hackatom.String(), []byte(`{"verifier":{}}`))
	release := ofWasm("execute", hackatom.String(), []byte(`{"release":{}}`), funds(10))
	for i, a := range []struct {
		name string
		to   *gethcommon.Address
		data []byte
	}{
		{"a Wasm query", nil, relay(wasm, verifier)},
		{"a Wasm record", nil, relay(wasm, ofWasm("queryRaw", hackatom.String(), []byte("config")))},
		{"no Wasm contract", nil, ignore(wasm, ofWasm("query", sdk.AccAddress(fresh[:]).String(), []byte(`{}`)))},
		{"no method of the Wasm precompile", nil, relay(wasm, []byte{1, 2, 3, 4})},
		{"a Wasm contract refuses its caller", nil, ignore(wasm, ofWasm("execute", hackatom.String(), []byte(`{"release":{}}`), funds(0)[:0]))},
		{"a Wasm contract without end", nil, relay(wasm, ofWasm("query", hackatom.String(), []byte(`{"recurse":{"depth":100000,"work":100000}}`)))},
		{"a Wasm contract sends its coins", &wasm, release},
		{"a new Wasm contract", &wasm, ofWasm("instantiate", "", hackatomCode, hackatomInit, "from the EVM", funds(3))},
	} {
		deliver(a.name, rich, legacy(uint64(16+i), 2_000_000, a.to, nil, a.data))
	}

	// Last, because it gets no gas meter. Go then counts what the block itself has
	// used, this node counts nothing, and a new contract records the block's gas.
	raw("an Ethereum message in a Cosmos transaction", must(txConfig.TxEncoder()(must(sims.GenSignedMockTx(
		rand.New(rand.NewSource(3)), txConfig, []sdk.Msg{wrap(rich, legacy(9, 21_000, &fresh, one, nil))}, coins(5_000), 200_000,
		testapp.HashChainID, []uint64{0}, []uint64{2}, c.Accounts[0])))))

	out.exportEvm(c)
	out.finish(c)
	c.App.Commit()
	ask := func(name, method string, req interface{ Marshal() ([]byte, error) }) {
		path, data := "/eth.evm.v1.Query/"+method, must(req.Marshal())
		res := c.App.Query(abci.RequestQuery{Path: path, Data: data})
		out.Queries = append(out.Queries, query{name, path, b64(data), b64(must(res.Marshal()))})
	}
	stored := crypto.CreateAddress(richAddr, 6)
	ask("params", "Params", &evm.QueryParamsRequest{})
	for _, a := range []struct{ name, address string }{
		{"a sender", richAddr.Hex()},
		{"a contract", token.Hex()},
		{"no account", "0x2000000000000000000000000000000000000002"},
		{"digits without 0x", richAddr.Hex()[2:]},
		{"bech32", sdk.AccAddress(richAddr[:]).String()},
		{"a Wasm address", sdk.AccAddress(make([]byte, 32)).String()},
		{"not an address", "nope"},
	} {
		ask("account of "+a.name, "EthAccount", &evm.QueryEthAccountRequest{Address: a.address})
		ask("balance of "+a.name, "Balance", &evm.QueryBalanceRequest{Address: a.address})
		ask("code of "+a.name, "Code", &evm.QueryCodeRequest{Address: a.address})
	}
	for _, key := range []string{"0x0", "1", "0x02", "", "0x9", "zz", gethcommon.Hash{31: 4}.Hex(), "0xffff" + gethcommon.Hash{31: 4}.Hex()[2:]} {
		ask(fmt.Sprintf("slot %q", key), "Storage", &evm.QueryStorageRequest{Address: stored.Hex(), Key: key})
	}
	ask("a slot of no address", "Storage", &evm.QueryStorageRequest{Address: "nope", Key: "0x0"})
	consensus := sdk.ConsAddress(c.Validator.PubKey().Address())
	ask("the validator", "ValidatorAccount", &evm.QueryValidatorAccountRequest{ConsAddress: consensus.String()})
	ask("another validator", "ValidatorAccount", &evm.QueryValidatorAccountRequest{ConsAddress: sdk.ConsAddress(fresh[:]).String()})
	ask("no validator", "ValidatorAccount", &evm.QueryValidatorAccountRequest{ConsAddress: "nope"})

	for _, name := range []string{"ucoin", "erc20/" + token.Hex(), token.Hex(), token.Hex()[2:], "uco", "ucoins", "", "0x", fresh.Hex(), "0x00" + token.Hex()[2:]} {
		ask(fmt.Sprintf("the mapping of %q", name), "FunTokenMapping", &evm.QueryFunTokenMappingRequest{Token: name})
	}

	hex := func(b []byte) string { return fmt.Sprintf("0x%x", b) }
	for _, a := range []struct {
		name, args string
		cap        uint64
	}{
		{"a view", fmt.Sprintf(`{"to":"%s","data":"%s"}`, token, hex(call("balanceOf", richAddr))), 0},
		{"a transfer of tokens", fmt.Sprintf(`{"from":"%s","to":"%s","data":"%s"}`, richAddr, token, hex(call("transfer", fresh, one))), 0},
		{"a transfer of wei", fmt.Sprintf(`{"from":"%s","to":"%s","value":"0x5"}`, richAddr, fresh), 0},
		{"a transfer with a price", fmt.Sprintf(`{"from":"%s","to":"%s","value":"0x5","gasPrice":"0xe8d4a51000"}`, richAddr, fresh), 0},
		{"a fee cap below the tip", fmt.Sprintf(`{"from":"%s","to":"%s","maxFeePerGas":"0x1","maxPriorityFeePerGas":"0x2"}`, richAddr, fresh), 0},
		{"both kinds of price", fmt.Sprintf(`{"from":"%s","to":"%s","gasPrice":"0x1","maxFeePerGas":"0x2"}`, richAddr, fresh), 0},
		{"more wei than there is", fmt.Sprintf(`{"from":"%s","to":"%s","value":"0xffffffffffffffffffffffff"}`, poorAddr, fresh), 0},
		{"a revert", fmt.Sprintf(`{"from":"%s","to":"%s","data":"%s"}`, poorAddr, token, hex(call("transfer", fresh, new(big.Int).Lsh(one, 200)))), 0},
		{"a token leaves for the bank", fmt.Sprintf(`{"from":"%s","to":"%s","data":"%s"}`, richAddr, funtoken,
			hex(must(embeds.SmartContract_FunToken.ABI.Pack("sendToBank", token, big.NewInt(7), sdk.AccAddress(fresh[:]).String())))), 0},
		{"a creation", fmt.Sprintf(`{"from":"%s","data":"%s"}`, richAddr, hex(erc20.Bytecode)), 0},
		{"the block", fmt.Sprintf(`{"from":"%s","data":"%s"}`, richAddr, hex(environment(false))), 0},
		{"a little gas", fmt.Sprintf(`{"from":"%s","to":"%s","gas":"0x7530","data":"%s"}`, richAddr, token, hex(call("transfer", fresh, one))), 0},
		{"too little gas", fmt.Sprintf(`{"from":"%s","to":"%s","gas":"0x100"}`, richAddr, fresh), 0},
		{"a cap on gas", fmt.Sprintf(`{"from":"%s","to":"%s","data":"%s"}`, richAddr, token, hex(call("transfer", fresh, one))), 30_000},
		{"a price", fmt.Sprintf(`{"to":"%s","data":"%s"}`, prices, hex(asks[0].data)), 0},
		{"a pair without a price", fmt.Sprintf(`{"data":"%s"}`, hex(noPrice)), 0},
		{"a Wasm query", fmt.Sprintf(`{"to":"%s","data":"%s"}`, wasm, hex(verifier)), 0},
		{"a Wasm contract sends its coins", fmt.Sprintf(`{"from":"%s","to":"%s","data":"%s"}`, richAddr, wasm, hex(release)), 0},
		{"no arguments", `{}`, 0},
		{"no JSON", `nope`, 0},
	} {
		limit := a.cap
		if limit == 0 {
			limit = 25_000_000
		}
		req := &evm.EthCallRequest{Args: []byte(a.args), GasCap: limit, ChainId: chainID.Int64(), ProposerAddress: consensus}
		ask("call: "+a.name, "EthCall", req)
		ask("estimate: "+a.name, "EstimateGas", req)
	}
	out.write()
}

// exportEvm records the EVM section of a genesis file with the records that it
// must restore.
func (out *file) exportEvm(c *testapp.HashChain) {
	genesis := c.App.EvmKeeper.ExportGenesis(c.Ctx())
	out.EvmGenesis = string(c.App.AppCodec().MustMarshalJSON(genesis))
	out.EvmRecords = map[string]string{}
	for key, value := range dump(c) {
		if strings.HasPrefix(key, "evm/") {
			out.EvmRecords[key] = value
		}
	}
}

// oracleAdapter makes the contract that the oracle precompile asks.
func oracleAdapter(c *testapp.HashChain) {
	contracts := wasmkeeper.NewDefaultPermissionKeeper(&c.App.WasmKeeper)
	owner := c.Addr(0)
	codeID, _, err := contracts.Create(c.Ctx(), owner, oracle.XOracleAdapterWasm, nil)
	if err != nil {
		panic(err)
	}
	msg := must(json.Marshal(oracle.XOracleAdapterInstantiateMsg{
		Owner: owner.String(),
		Mode:  oracle.XOracleAdapterFixtureMode(),
		LegacyMappings: []oracle.XOracleAdapterLegacyMapping{
			{Symbol: "ubtc:uusd", TokenIndex: 3}, {Symbol: "unibi:uusd", TokenIndex: 49},
		},
	}))
	address, _, err := contracts.Instantiate(c.Ctx(), codeID, owner, owner, msg, "x-oracle", nil)
	params := c.App.EvmKeeper.GetParams(c.Ctx())
	params.WasmPlugins = []evm.WasmPlugin{{Name: evm.WasmPluginNameXOracle, Addr: must(address, err).String()}}
	if err := c.App.EvmKeeper.SetParams(c.Ctx(), params); err != nil {
		panic(err)
	}
}

// relay is init code that calls to with data and deploys what it got back.
func relay(to gethcommon.Address, data []byte) []byte {
	const size = 53
	code := []byte{0x61, byte(len(data) >> 8), byte(len(data)), 0x60, size, 0x5f, 0x39} // CODECOPY
	code = append(code, 0x5f, 0x5f, 0x61, byte(len(data)>>8), byte(len(data)), 0x5f, 0x5f, 0x73)
	code = append(code, to[:]...)
	code = append(code, 0x62, 0x04, 0x93, 0xe0, 0xf1, 0x50)             // CALL with 300,000 gas, POP
	code = append(code, 0x3d, 0x5f, 0x5f, 0x3e, 0x3d, 0x5f, 0xf3, 0, 0) // RETURNDATACOPY, RETURN
	if len(code) > size {
		panic("the data does not follow the code")
	}
	return append(append(code, make([]byte, size-len(code))...), data...)
}

// ignore is relay without the answer: in an error that is Go's own source path.
func ignore(to gethcommon.Address, data []byte) []byte {
	code := relay(to, data)
	code[41] = 0 // STOP after the call
	return code
}

// environment is init code that puts what it sees of the block in slots 0 to 9,
// or else deploys it as the contract's code.
func environment(store bool) []byte {
	code := []byte{}
	for slot, op := range [][]byte{
		{0x41}, // COINBASE
		{0x42}, // TIMESTAMP
		{0x43}, // NUMBER
		{0x44}, // PREVRANDAO
		{0x45}, // GASLIMIT
		{0x46}, // CHAINID
		{0x47}, // SELFBALANCE
		{0x48}, // BASEFEE
		{0x3a}, // GASPRICE
		{0x60, 0x01, 0x40, 0x43, 0x40, 0x17, 0x32, 0x01}, // BLOCKHASH(1) | BLOCKHASH(NUMBER) + ORIGIN
	} {
		code = append(code, op...)
		if store {
			code = append(code, 0x60, byte(slot), 0x55) // SSTORE
		} else {
			code = append(code, 0x61, byte(slot*32>>8), byte(slot*32), 0x52) // MSTORE
		}
	}
	if store {
		return append(code, 0x00)
	}
	return append(code, 0x61, 0x01, 0x40, 0x5f, 0xf3) // RETURN 320 bytes
}
