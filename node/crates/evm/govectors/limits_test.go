package govectors

import (
	"bytes"
	"slices"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// TestLimits records the bounds on logs and on precompile input.
func TestLimits(t *testing.T) {
	r := newRunner(t)
	on := func(sdk.Context) bool { return true }
	r.deps.EvmKeeper.SetLogLimit(on)
	r.deps.EvmKeeper.SetPrecompileABILimit(on)
	r.fund(alice, nibi(1_000))
	r.account(alice, 0, nil)
	// Emits the first input word as a count of empty logs, then stores a slot.
	loop := addr(0xf300)
	r.account(loop, 1, asm(0, vm.CALLDATALOAD, vm.JUMPDEST, 0, 0, vm.LOG0, 1, vm.OpCode(vm.SWAP1), vm.SUB,
		dup(1), push([]byte{2}), vm.JUMPI, 1, 1, vm.SSTORE))
	// Emits one log with as many zero bytes as the first input word says.
	wide := addr(0xf301)
	r.account(wide, 1, asm(0, vm.CALLDATALOAD, 0, vm.LOG0, 1, 1, vm.SSTORE))
	r.begin()

	send := func(name string, to gethcommon.Address, data []byte) {
		r.run(tx{name: name, from: alice, to: &to, data: data, gas: 100_000_000})
	}
	send("few logs", loop, word(3))
	send("too many logs", loop, word(65_537))
	send("too much log data", wide, word(4*1024*1024+1))

	pack := func(method string, args ...any) []byte {
		bz, err := embeds.SmartContract_FunToken.ABI.Pack(method, args...)
		require.NoError(t, err)
		return bz
	}
	who := pack("whoAmI", alice.Hex())
	for _, c := range []struct {
		name string
		data []byte
	}{
		{"in bounds", who},
		{"no arguments", who[:4]},
		{"cut short", who[:30]},
		{"cut in a tail", who[:len(who)-40]},
		{"far offset", slices.Concat(who[:4], gethcommon.MaxHash[:], who[36:])},
		{"long string", slices.Concat(who[:36], word(1_000), who[68:])},
		{"empty string", pack("whoAmI", "")},
		{"spare bytes", slices.Concat(who, bytes.Repeat([]byte{1}, 40))},
	} {
		send("input: "+c.name, precompile.PrecompileAddr_FunToken, c.data)
	}
	r.saveOrCompare("../testdata/limits.json")
}
