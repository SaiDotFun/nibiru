package govectors

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	xoracle "github.com/NibiruChain/nibiru/v2/x/oracle"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// wasmQuery is a contract query that a precompile sends, run on its own.
type wasmQuery struct {
	Contract hexBytes `json:"contract"`
	Msg      hexBytes `json:"msg"`
	Gas      uint64   `json:"gas"`
	Answer   hexBytes `json:"answer"`
	Error    string   `json:"error"`
}

type oracleRecorder struct {
	*runner
	adapter sdk.AccAddress
}

// use makes a contract the oracle adapter, or removes the adapter.
func (o *oracleRecorder) use(adapter sdk.AccAddress) records {
	plugins := o.deps.EvmKeeper.EVMState().WasmPlugins
	if adapter == nil {
		require.NoError(o.t, plugins.Delete(o.ctx, evm.WasmPluginNameXOracle))
	} else {
		plugins.Insert(o.ctx, evm.WasmPluginNameXOracle, adapter)
	}
	o.adapter = adapter
	return o.diff()
}

// call runs in, which sends the given number of queries for pair.
func (o *oracleRecorder) call(in tx, pair string, queries int, before records) {
	var sent []wasmQuery
	if queries > 0 {
		msg, err := json.Marshal(xoracle.XOracleAdapterQueryMsg{
			LegacyExchangeRate: &xoracle.XOracleAdapterLegacyExchangeRateQuery{Symbol: pair},
		})
		require.NoError(o.t, err)
		ctx := o.ctx.WithGasMeter(sdk.NewGasMeter(plenty)).WithKVGasConfig(storetypes.KVGasConfig())
		answer, err := o.deps.App.WasmKeeper.QuerySmart(ctx, o.adapter, msg)
		q := wasmQuery{Contract: hexBytes(o.adapter), Msg: msg, Gas: ctx.GasMeter().GasConsumed(), Answer: answer}
		if err != nil {
			q.Error = err.Error()
			if strings.Contains(q.Error, ".go:") {
				q.Error = "left out"
			}
		}
		for range queries {
			sent = append(sent, q)
		}
	}
	o.run(in)
	rec := &o.out.Txs[len(o.out.Txs)-1]
	rec.WasmQueries, rec.Before = sent, before
}

func TestOracle(t *testing.T) {
	rng, count, path, large := seeded("oracle", 1, 60)
	o := &oracleRecorder{runner: newRunner(t)}
	o.randomHeader(rng)
	o.fund(alice, nibi(1_000))
	o.account(alice, 0, nil)

	keeper := wasmkeeper.NewDefaultPermissionKeeper(o.deps.App.WasmKeeper)
	instantiate := func(code []byte, msg any) sdk.AccAddress {
		id, _, err := keeper.Create(o.ctx, alice.Bytes(), code, &wasmtypes.AccessConfig{Permission: wasmtypes.AccessTypeEverybody})
		require.NoError(t, err)
		bz, err := json.Marshal(msg)
		require.NoError(t, err)
		contract, _, err := keeper.Instantiate(o.ctx, id, alice.Bytes(), nil, bz, "adapter", nil)
		require.NoError(t, err)
		return contract
	}
	fixture := instantiate(xoracle.XOracleAdapterWasm, xoracle.XOracleAdapterInstantiateMsg{
		Owner: sdk.AccAddress(alice.Bytes()).String(),
		Mode:  xoracle.XOracleAdapterFixtureMode(),
		LegacyMappings: []xoracle.XOracleAdapterLegacyMapping{
			{Symbol: "unibi:uusd", TokenIndex: 1}, {Symbol: "ubtc:uusd", TokenIndex: 2},
		},
	})
	code, err := os.ReadFile(sourceDir() + "/../testdata/answers.wasm")
	require.NoError(t, err)
	answers := instantiate(code, struct{}{})

	self := precompile.PrecompileAddr_Oracle
	call, static, twice := addr(0xf000), addr(0xf002), addr(0xf003)
	o.account(call, 1, forwarder(self, vm.CALL, vm.RETURN))
	o.account(static, 1, forwarder(self, vm.STATICCALL, vm.RETURN))
	o.account(twice, 1, asm(vm.CALLDATASIZE, 0, 0, vm.CALLDATACOPY,
		0, 0, vm.CALLDATASIZE, 0, self, vm.GAS, vm.STATICCALL, 1, vm.SSTORE,
		0, 0, vm.CALLDATASIZE, 0, self, vm.GAS, vm.STATICCALL, 2, vm.SSTORE,
		vm.RETURNDATASIZE, 0, 0, vm.RETURNDATACOPY, vm.RETURNDATASIZE, 0, vm.RETURN))
	o.begin()

	methods := []string{"queryExchangeRate", "chainLinkLatestRoundData"}
	pack := func(method, pair string) []byte {
		bz, err := embeds.SmartContract_Oracle.ABI.Pack(method, pair)
		require.NoError(t, err)
		return bz
	}
	both := func(name, pair string, queries int, before records) {
		for _, method := range methods {
			o.call(tx{name: name + ": " + method, from: alice, to: &self, data: pack(method, pair), gas: plenty}, pair, queries, before)
			before = nil
		}
	}
	// answer is the pair for which the test adapter gives this answer.
	answer := func(kind, value string) string {
		bz, err := json.Marshal(map[string]string{kind: value})
		require.NoError(t, err)
		return fmt.Sprintf("%x", bz)
	}
	ok := func(body string) string { return answer("ok", base64.StdEncoding.EncodeToString([]byte(body))) }

	both("no adapter", "unibi:uusd", 0, nil)
	before := o.use(fixture)
	for _, pair := range []string{"unibi:uusd", "ubtc:uusd", "uusdt:uusd"} {
		both(pair, pair, 1, before)
		before = nil
	}
	for i, text := range oddBytes {
		queries := 1
		if text == "" {
			queries = 0
		}
		both(fmt.Sprintf("odd pair %d", i), text, queries, nil)
	}
	pair := "unibi:uusd"
	for _, method := range methods {
		data := pack(method, pair)
		send := func(name string, to gethcommon.Address, data []byte, value int64, queries int) {
			o.call(tx{name: name + ": " + method, from: alice, to: &to, data: data, value: big.NewInt(value), gas: plenty}, pair, queries, nil)
		}
		send("call", call, data, 0, 1)
		send("static", static, data, 0, 1)
		send("twice", twice, data, 0, 2)
		send("with value", self, data, 5, 0)
		send("call with value", call, data, 5, 0)
		send("no arguments", self, data[:4], 0, 0)
		send("cut", self, data[:60], 0, 0)
		send("offset too large", self, append(append([]byte{}, data[:4]...), gethcommon.MaxHash[:]...), 0, 0)
	}
	unknown := []byte{1, 2, 3, 4}
	o.call(tx{name: "unknown method", from: alice, to: &self, data: unknown, gas: plenty}, "", 0, nil)
	o.call(tx{name: "short input", from: alice, to: &self, data: unknown[:3], gas: plenty}, "", 0, nil)

	before = o.use(answers)
	price := "138000000000000000000"
	bodies := []string{
		`{"symbol":"a","token_index":1,"price_18":"138000000000000000000","price_decimal":"138","decimals":18,"update_time_seconds":1700000000}`,
		`{"price_18":"` + price + `","update_time_seconds":1}`,
		`{"price_18":"` + price + `","update_time_seconds":null}`,
		`{"price_18":"` + price + `"}`,
		`{"price_18":"` + price + `","update_time_seconds":18446744073709551615}`,
		`{"price_18":"` + price + `","update_time_seconds":18446744073709551616}`,
		`{"price_18":"` + price + `","update_time_seconds":-1}`,
		`{"price_18":"` + price + `","update_time_seconds":1.0}`,
		`{"price_18":"` + price + `","update_time_seconds":"1"}`,
		`{"PRICE_18":"7","price_18":"8","Update_Time_Seconds":5,"unknown":[{}]}`,
		`{"price_18":"8","PRICE_18":"7"}`, `{"price_18":"8","price_18":null}`,
		`{"update_time_seconds":5,"update_time_seconds":null,"price_18":"1"}`,
		`{"price_18":"1","token_index":65536}`, `{"price_18":"1","decimals":256}`, `{"price_18":"1","decimals":true}`,
		`{"price_18":1}`, `{"price_18":["1"]}`, `{"price_18":{}}`, `{"symbol":1,"decimals":"x","price_18":"1"}`,
		`{}`, `null`, `[]`, `"text"`, `5`, `true`, ``,
		// Text that is not JSON, and half a surrogate pair in a value or a key.
		` `, `{`, `{"price_18":"1"`, `{"price_18":"1",}`, `{"price_18" "1"}`, `{price_18:"1"}`, `{"price_18":"1"} {}`,
		`{"price_18":"1","decimals":01}`, `{"price_18":"1","decimals":1.}`, `{"price_18":nul}`, `{"price_18":"\x"}`,
		`{"price_18":"\u12"}`, "{\"price_18\":\"\n\"}", "{\"price_18\":\"1\"}\xff", `[1,2`, `{"price_18":"1"]`,
		`{"price_18":"\ud800"}`, `{"price_18":"\udc00\ud800"}`, `{"price_18":"\ud83d\ude00"}`, `{"price_18":"\ud800\u0031"}`,
		`{"\ud800":1,"price_18":"2"}`, `{"price_18":"\\ud800"}`,
	}
	for _, p := range []string{
		"0", "-0", "+5", "-1", "", " 1", "1.5", "1e3", "0x10", "1_000", "abc", "007", "\\u0031", "\\u0000", "\xff", "\\\"", "é",
		new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(1)).String(),
		new(big.Int).Lsh(big.NewInt(1), 255).String(),
		new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)).String(),
		new(big.Int).Lsh(big.NewInt(1), 256).String(), "1" + strings.Repeat("0", 100) + "3",
	} {
		bodies = append(bodies, `{"price_18":"`+p+`","update_time_seconds":9}`)
	}
	for i, body := range bodies {
		both(fmt.Sprintf("answer %d", i), ok(body), 1, before)
		before = nil
	}
	for i, text := range []string{"price is too old", "price not found", ""} {
		both(fmt.Sprintf("contract error %d", i), answer("error", text), 1, nil)
	}

	// Random answers, callers and gas limits.
	for i := range count {
		seconds := []string{"null", fmt.Sprint(rng.Int63()), fmt.Sprint(rng.Uint64()), fmt.Sprint(rng.Intn(2_000_000_000))}[rng.Intn(4)]
		amount := new(big.Int).Rand(rng, new(big.Int).Lsh(big.NewInt(1), uint(1+rng.Intn(260))))
		pair := ok(fmt.Sprintf(`{"price_18":"%s","update_time_seconds":%s}`, amount, seconds))
		if rng.Intn(8) == 0 {
			pair = answer("error", fmt.Sprintf("error %d", rng.Intn(100)))
		}
		to := []gethcommon.Address{self, call, static, twice}[rng.Intn(4)]
		queries := 1
		if to == twice {
			queries = 2
		}
		o.call(tx{name: fmt.Sprintf("random %d", i), from: alice, to: &to,
			data: pack(methods[rng.Intn(2)], pair), gas: plenty}, pair, queries, nil)
	}
	if large {
		o.save(path)
		return
	}
	o.saveOrCompare(path)
}
