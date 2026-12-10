package precompile

import (
	"math/big"
	"strings"
	"testing"

	gethabi "github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm/embeds"
)

func TestPrecompileABIAllowsCanonicalCalls(t *testing.T) {
	type executeMsg struct {
		ContractAddr string
		MsgArgs      []byte
		Funds        []WasmBankCoin
	}
	wasmABI := embeds.SmartContract_Wasm.ABI
	for _, tc := range []struct {
		name string
		msgs []executeMsg
	}{
		{name: "empty array"},
		{
			name: "nested execute messages",
			msgs: []executeMsg{
				{ContractAddr: "first", MsgArgs: []byte(`{"ping":{}}`)},
				{
					ContractAddr: "second",
					MsgArgs:      []byte(`{"hello":{}}`),
					Funds:        []WasmBankCoin{{Denom: "unibi", Amount: big.NewInt(1)}},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertCanonicalInput(t, wasmABI, string(WasmMethod_executeMulti), tc.msgs)
		})
	}

	t.Run("fixed arrays with static and dynamic elements", func(t *testing.T) {
		abi, err := gethabi.JSON(strings.NewReader(`[
			{"type":"function","name":"store","inputs":[{"name":"ids","type":"uint64[2]"},{"name":"data","type":"bytes[2]"}]}
		]`))
		require.NoError(t, err)
		assertCanonicalInput(t, &abi, "store", [2]uint64{9, 10}, [2][]byte{[]byte("abc"), nil})
	})
}

func assertCanonicalInput(t *testing.T, abi *gethabi.ABI, name string, args ...any) {
	t.Helper()
	input, err := abi.Pack(name, args...)
	require.NoError(t, err)
	wantArgs, err := abi.Methods[name].Inputs.Unpack(input[4:])
	require.NoError(t, err)
	for _, boundDecode := range []bool{false, true} {
		method, gotArgs, err := decomposeInput(abi, input, boundDecode)
		require.NoError(t, err)
		require.Equal(t, name, method.Name)
		require.Equal(t, wantArgs, gotArgs)
	}
}
