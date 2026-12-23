package govectors

import (
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	sdkmath "cosmossdk.io/math"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// coin has the field names that the ABI encoder looks for.
type coin struct {
	Denom  string   `json:"denom"`
	Amount *big.Int `json:"amount"`
}

type execute struct {
	ContractAddr string `json:"contractAddr"`
	MsgArgs      []byte `json:"msgArgs"`
	Funds        []coin `json:"funds"`
}

// sourceDir is the folder of this file, wherever the test runs.
func sourceDir() string {
	_, here, _, _ := runtime.Caller(0)
	return filepath.Dir(here)
}

func TestWasm(t *testing.T) {
	r := newRunner(t, "wasm")
	bank := r.deps.App.BankKeeper
	require.NoError(t, bank.SetParams(r.ctx, banktypes.DefaultParams()))
	r.fund(alice, nibi(1_000))
	r.account(alice, 0, nil)
	r.fund(bob, nibi(1))
	r.account(bob, 0, nil)
	coins := sdk.NewCoins(sdk.NewCoin("ucoin", sdkmath.NewInt(1_000_000)))
	require.NoError(t, bank.MintCoins(r.ctx, evm.ModuleName, coins))
	require.NoError(t, bank.SendCoinsFromModuleToAccount(r.ctx, evm.ModuleName, alice.Bytes(), coins))

	keeper := wasmkeeper.NewDefaultPermissionKeeper(r.deps.App.WasmKeeper)
	root := filepath.Join(sourceDir(), "../../../..")
	var codes []uint64
	for _, name := range []string{"hello_world_counter.wasm", "infinite_loop.wasm", "bank_transfer.wasm"} {
		r.out.WasmFiles = append(r.out.WasmFiles, "evm/precompile/test/"+name)
		code, err := os.ReadFile(filepath.Join(root, "evm/precompile/test", name))
		require.NoError(t, err)
		id, _, err := keeper.Create(r.ctx, alice.Bytes(), code, &wasmtypes.AccessConfig{Permission: wasmtypes.AccessTypeEverybody})
		require.NoError(t, err)
		codes = append(codes, id)
	}
	counter, _, err := keeper.Instantiate(r.ctx, codes[0], alice.Bytes(), alice.Bytes(), []byte(`{"count": 5}`), "counter", nil)
	require.NoError(t, err)

	wasm, self := embeds.SmartContract_Wasm, precompile.PrecompileAddr_Wasm
	call, undo, static, catcher := addr(0xf000), addr(0xf001), addr(0xf002), addr(0xf003)
	r.account(call, 1, forwarder(self, vm.CALL, vm.RETURN))
	r.account(undo, 1, forwarder(self, vm.CALL, vm.REVERT))
	r.account(static, 1, forwarder(self, vm.STATICCALL, vm.RETURN))
	r.account(catcher, 1, asm(vm.CALLDATASIZE, 0, 0, vm.CALLDATACOPY,
		0, 0, vm.CALLDATASIZE, 0, 0, undo, vm.GAS, vm.CALL, 1, vm.SSTORE,
		0, 0, vm.CALLDATASIZE, 0, 0, call, vm.GAS, vm.CALL, 2, vm.SSTORE))
	for _, a := range []gethcommon.Address{call, undo} {
		require.NoError(t, bank.SendCoins(r.ctx, alice.Bytes(), a.Bytes(),
			sdk.NewCoins(sdk.NewCoin("ucoin", sdkmath.NewInt(1_000)))))
	}
	r.begin()

	pack := func(method string, args ...any) []byte {
		bz, err := wasm.ABI.Pack(method, args...)
		require.NoError(t, err)
		return bz
	}
	msg := func(s string) []byte { return []byte(s) }
	none := []coin{}
	funds := []coin{{"ucoin", big.NewInt(30)}}
	add := msg(`{"increment": {}}`)
	inputs := map[string][]byte{
		"execute with funds":   pack("execute", counter.String(), add, funds),
		"instantiate":          pack("instantiate", "", codes[0], msg(`{"count": 1}`), "from evm", funds),
		"multi":                pack("executeMulti", []execute{{counter.String(), add, none}, {counter.String(), add, funds}}),
		"execute":              pack("execute", counter.String(), add, none),
		"execute bad json":     pack("execute", counter.String(), msg(`{"increment"`), none),
		"execute bad address":  pack("execute", "nobody", add, none),
		"query":                pack("query", counter.String(), msg(`{"count": {}}`)),
		"query raw":            pack("queryRaw", counter.String(), msg("state")),
		"query raw, no record": pack("queryRaw", counter.String(), msg("none")),
		"multi, none":          pack("executeMulti", []execute{}),
	}
	names := make([]string, 0, len(inputs))
	for name := range inputs {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		r.run(tx{name: "direct: " + name, from: alice, to: &self, data: inputs[name], gas: plenty})
		r.run(tx{name: "call: " + name, from: alice, to: &call, data: inputs[name], gas: plenty})
		r.run(tx{name: "undone, then done: " + name, from: alice, to: &catcher, data: inputs[name], gas: plenty})
		r.run(tx{name: "static: " + name, from: alice, to: &static, data: inputs[name], gas: plenty})
	}
	for gas := uint64(50_000); gas <= 300_000; gas += 25_000 {
		r.run(tx{name: fmt.Sprintf("gas %d: execute", gas), from: alice, to: &self, data: inputs["execute with funds"], gas: gas})
	}
	r.saveOrCompare("../testdata/wasm.json")
}
