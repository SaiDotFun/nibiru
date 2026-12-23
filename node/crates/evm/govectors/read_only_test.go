package govectors

import (
	"fmt"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
)

// TestReadOnly records opcodes that write in a read-only frame, with gas just
// below and above their price. geth charges an opcode before it refuses it.
//
// Only the outermost frame of a message gives its reason. A message starts
// read-only if a precompile sends it that a read-only frame called. So each
// case is a token whose balanceOf writes, asked through FunToken.balance.
func TestReadOnly(t *testing.T) {
	r := newRunner(t)
	r.fund(alice, nibi(1_000))
	r.account(alice, 0, nil)
	self := precompile.PrecompileAddr_FunToken
	// pass hands its input on and returns the output, whatever the outcome.
	pass := func(to gethcommon.Address) []byte {
		return asm(vm.CALLDATASIZE, 0, 0, vm.CALLDATACOPY,
			0, 0, vm.CALLDATASIZE, 0, to, vm.GAS, vm.STATICCALL, vm.POP,
			vm.RETURNDATASIZE, 0, 0, vm.RETURNDATACOPY, vm.RETURNDATASIZE, 0)
	}
	reader, static, storer := addr(0xf000), addr(0xf001), addr(0xf002)
	r.account(reader, 1, asm(pass(self), vm.RETURN)) // runs read-only
	r.account(static, 1, asm(pass(reader), vm.RETURN))
	// Stores the hash of the reason.
	r.account(storer, 1, asm(pass(reader), vm.KECCAK256, 1, vm.SSTORE))

	existing, missing := bob, nobody
	r.fund(existing, nibi(1))
	r.account(existing, 0, nil)
	send := func(op vm.OpCode, to gethcommon.Address, value int) []byte {
		return asm(0, 0, 0, 0, value, to, 0, op)
	}
	ops := []struct {
		name  string
		code  []byte
		price int
	}{
		{"SSTORE, new value", asm(7, 1, vm.SSTORE), 22_100},
		{"SSTORE, same value", asm(0, 1, vm.SSTORE), 2_200},
		{"SSTORE, read before", asm(1, vm.SLOAD, vm.POP, 7, 1, vm.SSTORE), 20_000},
		{"LOG0", asm(0, 0, vm.LOG0), 375},
		{"LOG0 with data", asm(100, 0, vm.LOG0), 1_187},
		{"LOG2", asm(1, 2, 40, 10, vm.LOG2), 1_451},
		{"LOG4", asm(1, 2, 3, 4, 0, 0, vm.LOG4), 1_875},
		{"CREATE", asm(0, 0, 0, vm.CREATE), 32_000},
		{"CREATE with code", asm(100, 0, 0, vm.CREATE), 32_020},
		{"CREATE2", asm(0, 0, 0, 0, vm.CREATE2), 32_000},
		{"CREATE2 with code", asm(9, 100, 0, 0, vm.CREATE2), 32_044},
		{"SELFDESTRUCT to a new account", asm(missing, vm.SELFDESTRUCT), 7_600},
		{"SELFDESTRUCT to an account", asm(existing, vm.SELFDESTRUCT), 7_600},
		{"SELFDESTRUCT of coins to a new account", asm(missing, vm.SELFDESTRUCT), 32_600},
		{"CALL with value to a new account", send(vm.CALL, missing, 1), 36_600},
		{"CALL with value to an account", send(vm.CALL, existing, 1), 11_600},
		{"CALL without value", send(vm.CALL, existing, 0), 2_600},
		{"CALLCODE with value", send(vm.CALLCODE, existing, 1), 11_600},
	}
	tokens := make([]gethcommon.Address, len(ops))
	for i, op := range ops {
		// Spends gas until less is left than the owner's address, as a number.
		code := asm(vm.JUMPDEST, vm.GAS, 4, vm.CALLDATALOAD, vm.LT, 0, vm.JUMPI,
			op.code, 1, 0, vm.MSTORE, 32, 0, vm.RETURN)
		tokens[i] = addr(0xe000 + int64(i))
		r.account(tokens[i], 1, code)
		if op.name == "SELFDESTRUCT of coins to a new account" {
			r.fund(tokens[i], nibi(1))
		}
		require.NoError(t, r.deps.EvmKeeper.FunTokens.SafeInsert(r.ctx, tokens[i], fmt.Sprintf("utoken%d", i), false))
	}
	r.begin()

	run := func(name string, to gethcommon.Address, token, gas int) {
		data, err := embeds.SmartContract_FunToken.ABI.Pack("balance", addr(int64(gas)), tokens[token])
		require.NoError(t, err)
		r.run(tx{name: name, from: alice, to: &to, data: data, gas: plenty})
	}
	for i, op := range ops {
		// The loop stops up to 23 gas lower, and the operands cost some more.
		for _, more := range []int{-300, -20, 0, 10, 20, 30, 40, 50, 60, 80, 300, 3_000} {
			if gas := op.price + more; gas > 0 {
				run(fmt.Sprintf("%s, gas near %d", op.name, gas), static, i, gas)
			}
		}
		for _, gas := range []int{op.price - 100, op.price + 200} {
			run(fmt.Sprintf("%s, gas near %d, stored", op.name, gas), storer, i, gas)
		}
	}
	for i, op := range ops[:3] {
		for _, gas := range []int{200, 2_290, 2_310, 2_330, 2_350} {
			run(fmt.Sprintf("%s, gas near %d", op.name, gas), static, i, gas)
		}
	}
	r.saveOrCompare("../testdata/read_only.json")
}
