package govectors

import (
	"bytes"
	"fmt"
	"math/big"
	"math/rand"
	"slices"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm/precompile"
)

func addr(n int64) gethcommon.Address { return gethcommon.BigToAddress(big.NewInt(n)) }

var (
	alice   = addr(0xa11ce)
	bob     = addr(0xb0b)
	ghost   = addr(0x60057) // coins but no auth account
	nobody  = addr(0xdead1)
	nobody2 = addr(0xdead2)
)

// asm assembles opcodes, raw bytes, and integers or addresses to push.
func asm(parts ...any) (out []byte) {
	for _, part := range parts {
		switch p := part.(type) {
		case vm.OpCode:
			out = append(out, byte(p))
		case []byte:
			out = append(out, p...)
		case int:
			out = append(out, push(big.NewInt(int64(p)).Bytes())...)
		case gethcommon.Address:
			out = append(out, push(p.Bytes())...)
		default:
			panic(fmt.Sprintf("asm: %T", p))
		}
	}
	return out
}

func word(n int64) []byte { return gethcommon.BigToHash(big.NewInt(n)).Bytes() }

// dup is DUP1 to DUP16, which geth declares as plain integers.
func dup(n int) vm.OpCode { return vm.OpCode(vm.DUP1 + n - 1) }

func push(bz []byte) []byte {
	if len(bz) == 0 {
		return []byte{byte(vm.PUSH0)}
	}
	return append([]byte{byte(vm.PUSH1) + byte(len(bz)-1)}, bz...)
}

// call leaves the success flag on the stack. Input and output are 32 bytes at
// memory 0 and 32.
func call(op vm.OpCode, to gethcommon.Address, value, gas int) []byte {
	code := asm(32, 32, 32, 0)
	if op == vm.CALL || op == vm.CALLCODE {
		code = append(code, asm(value)...)
	}
	return append(code, asm(to, gas, op)...)
}

func sstore(slot, value int) []byte { return asm(value, slot, vm.SSTORE) }

// deploy is init code that returns the given runtime code.
func deploy(runtime []byte) []byte {
	head := func(offset int) []byte {
		return asm(push([]byte{byte(len(runtime) >> 8), byte(len(runtime))}), dup(1),
			push([]byte{byte(offset)}), 0, vm.CODECOPY, 0, vm.RETURN)
	}
	return append(head(len(head(0))), runtime...)
}

// memory writes data to memory at 0, word by word.
func memory(data []byte) (code []byte) {
	for i := 0; i < len(data); i += 32 {
		word := make([]byte, 32)
		copy(word, data[i:])
		code = append(code, asm(push(word), push([]byte{byte(i >> 8), byte(i)}), vm.MSTORE)...)
	}
	return code
}

// create puts init code in memory and creates it.
func create(op vm.OpCode, init []byte, value, salt int) []byte {
	code := memory(init)
	if op == vm.CREATE2 {
		code = append(code, asm(salt)...)
	}
	return append(code, asm(push([]byte{byte(len(init) >> 8), byte(len(init))}), 0, value, op)...)
}

func scenarios(r *runner) {
	r.fund(alice, nibi(1_000))
	r.account(alice, 7, nil)
	r.fund(bob, big.NewInt(1_500_000_000_001))
	r.account(bob, 0, nil)
	r.fund(ghost, nibi(5))

	contracts := int64(0xc000)
	contract := func(balance int64, code ...any) gethcommon.Address {
		contracts++
		a := addr(contracts)
		if balance > 0 {
			r.fund(a, big.NewInt(balance))
		}
		r.account(a, 1, asm(code...))
		return a
	}
	ret32 := asm(0, vm.MSTORE, 32, 0, vm.RETURN)

	counter := contract(0, 0, vm.SLOAD, 1, vm.ADD, dup(1), 0, vm.SSTORE, ret32)
	reverter := contract(0, sstore(1, 9), asm(0x42, 0, vm.MSTORE, 32, 0, vm.REVERT))
	burner := contract(0, sstore(1, 9), vm.INVALID)
	storeCaller := contract(100, vm.CALLER, 1, vm.SSTORE, vm.CALLVALUE, 2, vm.SSTORE, vm.ADDRESS, 3, vm.SSTORE)
	clearer := contract(0, sstore(5, 0), sstore(6, 0), sstore(7, 3), sstore(7, 0))
	for slot := int64(5); slot <= 6; slot++ {
		r.deps.EvmKeeper.SetState(r.ctx, clearer, gethcommon.BigToHash(big.NewInt(slot)),
			gethcommon.BigToHash(big.NewInt(77)).Bytes())
	}
	bomb := contract(5_000_000_000_123, vm.CALLDATASIZE, push([]byte{8}), vm.JUMPI,
		nobody2, vm.SELFDESTRUCT, []byte{0, 0, 0, 0})
	selfBomb := contract(999, vm.ADDRESS, vm.SELFDESTRUCT)
	catcher := contract(1_000_000,
		call(vm.CALL, reverter, 5, 50_000), 1, vm.SSTORE,
		vm.RETURNDATASIZE, 2, vm.SSTORE, 32, vm.MLOAD, 3, vm.SSTORE,
		call(vm.CALL, burner, 0, 30_000), 4, vm.SSTORE,
		call(vm.CALL, counter, 0, 60_000), 5, vm.SSTORE,
		0, dup(1), vm.LOG0)
	delegator := contract(50, call(vm.DELEGATECALL, storeCaller, 0, 100_000),
		call(vm.CALLCODE, storeCaller, 3, 100_000), vm.ADD, ret32)
	static := contract(0, call(vm.STATICCALL, counter, 0, 60_000), 1, vm.SSTORE,
		call(vm.STATICCALL, reverter, 0, 60_000), 2, vm.SSTORE)
	toNobody := contract(1_000_000, call(vm.CALL, nobody, 0, 50_000), call(vm.CALL, nobody, 1, 50_000),
		call(vm.CALL, ghost, 1, 50_000), vm.ADD, vm.ADD, ret32)
	poor := contract(3, call(vm.CALL, bob, 4, 50_000), vm.ISZERO, 1, vm.SSTORE)
	recursor := contract(0, call(vm.CALL, addr(contracts+1), 0, 0xffffff), 1, vm.SSTORE)
	dead := deploy(asm(vm.CALLER, vm.SELFDESTRUCT))
	factory := contract(1_000_000,
		create(vm.CREATE, deploy(asm(sstore(1, 1), vm.STOP)), 5, 0), 1, vm.SSTORE,
		create(vm.CREATE2, dead, 9, 1), dup(1), 2, vm.SSTORE,
		// Destroy the new contract, send it more value, and create it again.
		dup(1), 0, 0, 0, 0, 0, dup(6), vm.GAS, vm.CALL, vm.POP,
		0, 0, 0, 0, 7, dup(6), vm.GAS, vm.CALL, 3, vm.SSTORE,
		create(vm.CREATE2, dead, 0, 1), 4, vm.SSTORE,
		create(vm.CREATE, asm(0, 0, vm.REVERT), 1, 0), 5, vm.SSTORE,
		create(vm.CREATE, asm(0xEF, 0, vm.MSTORE8, 1, 0, vm.RETURN), 1, 0), 6, vm.SSTORE)
	collider := contract(0, create(vm.CREATE2, deploy(asm(vm.STOP)), 0, 3), 1, vm.SSTORE,
		create(vm.CREATE2, deploy(asm(vm.STOP)), 0, 3), 2, vm.SSTORE)
	env := contract(0, vm.ORIGIN, 1, vm.SSTORE, vm.GASPRICE, 2, vm.SSTORE, vm.COINBASE, 3, vm.SSTORE,
		vm.TIMESTAMP, 4, vm.SSTORE, vm.NUMBER, 5, vm.SSTORE, vm.PREVRANDAO, 6, vm.SSTORE,
		vm.GASLIMIT, 7, vm.SSTORE, vm.CHAINID, 8, vm.SSTORE, vm.BASEFEE, 9, vm.SSTORE,
		1_233, vm.BLOCKHASH, 10, vm.SSTORE, 1_234, vm.BLOCKHASH, 11, vm.SSTORE, 900, vm.BLOCKHASH, 12, vm.SSTORE)
	inspect := contract(0, ghost, vm.EXTCODEHASH, 1, vm.SSTORE, nobody, vm.EXTCODEHASH, 2, vm.SSTORE,
		bob, vm.EXTCODEHASH, 3, vm.SSTORE, counter, vm.EXTCODEHASH, 4, vm.SSTORE,
		ghost, vm.BALANCE, 5, vm.SSTORE, counter, vm.EXTCODESIZE, 6, vm.SSTORE)
	const unopened = 0x60058 // coins but no account, like ghost
	r.fund(addr(unopened), nibi(1))
	inspectUnopened := contract(0, addr(unopened), vm.EXTCODEHASH, 1, vm.SSTORE,
		addr(unopened), vm.BALANCE, 2, vm.SSTORE, addr(unopened), vm.EXTCODESIZE, 3, vm.SSTORE)
	r.begin()

	to := func(name string, a gethcommon.Address, value int64, gas uint64, data ...byte) txRecord {
		return r.run(tx{name: name, from: alice, to: &a, value: big.NewInt(value), gas: gas, data: data})
	}
	to("send to an account", bob, 1_000_000_000_003, 21_000)
	to("send to an address without an account", nobody, 5, 21_000)
	to("empty call to an unused address", addr(0xdead3), 0, 30_000)
	r.run(tx{name: "sender without an account", from: ghost, to: &bob, value: big.NewInt(9)})
	r.run(tx{name: "more value than the balance", from: bob, to: &alice, value: nibi(50)})
	to("count", counter, 0, 0)
	to("count again", counter, 0, 0)
	to("revert", reverter, 3, 0)
	to("invalid opcode", burner, 3, 50_000)
	to("refund", clearer, 0, 0)
	to("caught failures", catcher, 0, 0)
	to("delegate and callcode", delegator, 11, 0)
	to("static", static, 0, 0)
	to("value to unused addresses", toNobody, 0, 0)
	to("value beyond the contract's balance", poor, 0, 0)
	to("recursion", recursor, 0, 3_000_000)
	to("destroy", bomb, 77, 0)
	to("call a destroyed contract", bomb, 1, 0)
	to("destroy into itself", selfBomb, 5, 0)
	to("factory", factory, 0, 200_000_000)
	to("create twice at one address", collider, 0, 0)
	to("environment", env, 0, 0)
	to("inspect accounts", inspect, 0, 0)
	to("inspect coins without an account", inspectUnopened, 0, 0)
	to("out of gas", counter, 0, 21_500)
	to("sha256", addr(2), 1, 0, 1, 2, 3)
	to("identity", addr(4), 0, 0, 1, 2, 3)
	to("bad curve point", addr(6), 0, 60_000, 1)
	modulus := gethcommon.FromHex("0x30644e72e131a029b85045b68181585d97816a916871ca8d3c208c16d87cfd47")
	to("curve coordinate at the modulus", addr(6), 0, 60_000, modulus...)
	to("curve coordinate past the modulus", addr(6), 0, 60_000, gethcommon.MaxHash[:]...)
	to("curve pairs cut short", addr(8), 0, 90_000, 1)
	to("curve pairs, none", addr(8), 0, 90_000)
	to("curve multiplication", addr(7), 0, 60_000, append(append(word(1), word(2)...), word(9)...)...)
	to("blake2 with a bad length", addr(9), 0, 60_000, 1)
	to("blake2 with a bad flag", addr(9), 0, 60_000, append(make([]byte, 212), 7)...)
	to("modexp", addr(5), 0, 60_000, slices.Concat(word(1), word(1), word(1), []byte{3, 5, 7})...)
	to("p256 with a bad length", addr(0x100), 0, 60_000, 1)
	to("p256 with a bad signature", addr(0x100), 0, 60_000, make([]byte, 160)...)
	r.run(tx{
		name: "access list", from: alice, to: &counter,
		accessList: gethcore.AccessList{
			{Address: counter, StorageKeys: []gethcommon.Hash{{}}}, {Address: nobody, StorageKeys: []gethcommon.Hash{}},
		},
	})
	r.run(tx{name: "deploy", from: alice, data: deploy(asm(1, ret32)), value: big.NewInt(4)})
	r.run(tx{name: "deploy nothing", from: alice, data: []byte{byte(vm.STOP)}})
	r.run(tx{name: "deploy reverts", from: alice, data: asm(0x55, 0, vm.MSTORE, 32, 0, vm.REVERT), value: big.NewInt(4)})
	r.run(tx{name: "deploy too large", from: alice, data: asm(24_577, 0, vm.RETURN), gas: 9_000_000})
	r.run(tx{name: "deploy without gas for the code", from: alice, data: asm(2_000, 0, vm.RETURN), gas: 100_000})
	r.run(tx{name: "deploy destroys itself", from: alice, data: asm(bob, vm.SELFDESTRUCT), value: big.NewInt(4)})
	big32 := push(gethcommon.FromHex("0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"))
	big8 := push(gethcommon.FromHex("0xfffffffffffffff0"))
	huge := push(gethcommon.FromHex("0x2000000000"))
	full := bytes.Repeat([]byte{byte(vm.PUSH0)}, 1_024)
	for _, f := range []struct {
		name string
		gas  uint64 // left after the intrinsic cost; 0 means plenty
		code []byte
	}{
		{"undefined opcode", 0, []byte{0x0c}},
		{"later opcode", 0, asm(0, vm.TLOAD)},
		{"later opcode without its gas", 50, asm(0, vm.TLOAD)},
		{"designated invalid opcode", 0, asm(vm.INVALID)},
		{"stack underflow", 0, asm(1, vm.ADD)},
		{"stack underflow without gas", 2, asm(vm.ADD)},
		{"stack underflow in a call", 0, asm(1, 1, 1, 1, 1, vm.CALL)},
		{"stack underflow in create2", 0, asm(0, 0, 0, vm.CREATE2)},
		{"stack overflow", 0, append(full, byte(vm.PUSH0))},
		{"stack overflow without gas", 2_049, append(full, byte(vm.PUSH0))},
		{"stack overflow by dup", 0, append(full, byte(vm.DUP1))},
		{"bad jump", 0, asm(9, vm.JUMP)},
		{"bad conditional jump", 0, asm(1, 9, vm.JUMPI)},
		{"return data out of bounds", 0, asm(9, 0, 0, vm.RETURNDATACOPY)},
		{"return data out of bounds without gas", 12, asm(9, 0, 0, vm.RETURNDATACOPY)},
		{"constant gas", 4, asm(1, 1, vm.ADD)},
		{"memory gas", 10, asm(200, vm.MLOAD)},
		{"memory offset beyond 64 bits", 0, asm(big32, vm.MLOAD)},
		{"memory offset beyond 64 bits without gas", 4, asm(big32, vm.MLOAD)},
		{"memory end beyond 64 bits", 0, asm(big8, vm.MLOAD)},
		{"memory beyond geth's limit", 0, asm(huge, vm.MLOAD)},
		{"memory length beyond 64 bits", 0, asm(big32, 0, vm.KECCAK256)},
		{"log length beyond geth's limit", 0, asm(huge, 0, vm.LOG0)},
		{"return beyond geth's limit", 0, asm(huge, 0, vm.RETURN)},
		{"copy beyond geth's limit", 0, asm(huge, 0, 0, vm.CODECOPY)},
		{"store at the sentry", 2_304, asm(1, 1, vm.SSTORE)},
		{"store without gas", 2_400, asm(1, 1, vm.SSTORE)},
		{"load without gas", 1_000, asm(1, vm.SLOAD)},
		{"cold balance without gas", 1_000, asm(nobody2, vm.BALANCE)},
		{"cold call without gas", 1_000, call(vm.CALL, nobody2, 0, 0)},
		{"cold call without constant gas", 60, call(vm.CALL, nobody2, 0, 0)},
		{"warm call without gas for value", 1_000, call(vm.CALL, alice, 1, 0)},
		{"cold call without gas for value", 5_000, call(vm.CALL, nobody2, 1, 0)},
		{"call memory beyond geth's limit", 0, asm(0, 0, huge, 0, 0, alice, 0, vm.CALL)},
		{"call memory beyond 64 bits", 0, asm(0, 0, big32, 0, 0, alice, 0, vm.CALL)},
		{"static call without gas", 1_000, call(vm.STATICCALL, nobody2, 0, 0)},
		{"init code too large", 0, asm(49_153, 0, 0, vm.CREATE)},
		{"init code too large in create2", 0, asm(0, 49_200, 0, 0, vm.CREATE2)},
		{"init code beyond geth's limit", 0, asm(huge, 0, 0, vm.CREATE)},
		{"create without gas", 31_000, asm(0, 0, 0, vm.CREATE)},
		{"create without gas for memory", 32_010, asm(4_000, 0, 0, vm.CREATE)},
		{"destroy without gas", 5_100, asm(nobody2, vm.SELFDESTRUCT)},
		{"exp without gas", 40, asm(255, 2, vm.EXP)},
	} {
		gas := uint64(0)
		if f.gas > 0 {
			cost, err := core.IntrinsicGas(f.code, nil, true, true, true, false)
			require.NoError(r.t, err)
			gas = cost + f.gas
		}
		r.run(tx{name: f.name, from: alice, data: f.code, gas: gas})
	}
}

// opcodes runs every byte as a program of one instruction, once with an empty
// stack and once with enough operands.
func opcodes(r *runner) {
	r.fund(alice, nibi(1_000))
	r.account(alice, 7, nil)
	r.begin()
	for b := range 256 {
		operands := bytes.Repeat([]byte{byte(vm.PUSH0)}, 17)
		r.run(tx{name: fmt.Sprintf("opcode %#x, empty stack", b), from: alice, data: []byte{byte(b)}, gas: 100_000})
		r.run(tx{name: fmt.Sprintf("opcode %#x", b), from: alice, data: append(operands, byte(b)), gas: 100_000})
	}
}

// randomPrograms fills a pool of contracts with generated code that calls,
// creates and destroys within the pool, then sends messages at them.
func randomPrograms(r *runner, rng *rand.Rand, count int) {
	g := randomPool(r, rng)
	r.begin()
	for i := range count {
		in := g.message()
		in.name = fmt.Sprintf("random %d", i)
		in.from = []gethcommon.Address{alice, bob, ghost}[rng.Intn(3)]
		r.run(in)
	}
}

const poolSize = 24

// randomPool funds the senders and deploys the contracts.
func randomPool(r *runner, rng *rand.Rand) *generator {
	r.fund(alice, nibi(1_000_000))
	r.account(alice, 0, nil)
	r.fund(bob, nibi(1))
	r.account(bob, 3, nil)
	r.fund(ghost, nibi(5))
	pool := []gethcommon.Address{alice, bob, ghost, nobody, nobody2, {}}
	for i := int64(1); i <= 9; i++ {
		pool = append(pool, addr(i))
	}
	pool = append(pool, addr(0x100))
	for i := int64(0); i < poolSize; i++ {
		pool = append(pool, addr(0xc000+i))
	}
	g := &generator{Rand: rng, pool: pool}
	for i := int64(0); i < poolSize; i++ {
		a := addr(0xc000 + i)
		r.fund(a, big.NewInt(rng.Int63n(3_000_000_000_000)))
		r.account(a, 1, g.program(4+rng.Intn(24), 0))
		for slot := int64(0); slot < 4; slot++ {
			if rng.Intn(2) == 0 {
				r.deps.EvmKeeper.SetState(r.ctx, a, gethcommon.BigToHash(big.NewInt(slot)),
					gethcommon.BigToHash(big.NewInt(1+rng.Int63n(3))).Bytes())
			}
		}
	}
	return g
}

// message calls a contract of the pool, or sometimes anything in it, or
// deploys a program. The caller sets the name and sender.
func (g *generator) message() tx {
	in := tx{
		gas: 100_000 + uint64(g.Intn(1_500_000)), value: big.NewInt(int64(g.Intn(3)) * g.Int63n(2_000_000_000_000)),
	}
	if g.Intn(5) == 0 {
		in.data = g.program(4+g.Intn(20), 0)
	} else {
		to := addr(0xc000 + g.Int63n(poolSize))
		if g.Intn(6) == 0 {
			to = g.addr()
		}
		in.to = &to
		in.data = make([]byte, g.Intn(70))
		g.Read(in.data)
	}
	if g.Intn(4) == 0 {
		in.accessList = gethcore.AccessList{{Address: g.addr(), StorageKeys: []gethcommon.Hash{{}}}}
	}
	return in
}

type generator struct {
	*rand.Rand
	pool []gethcommon.Address
	// input makes precompile input. Programs then call the FunToken precompile,
	// and call each other only with opcodes that may change state.
	input func() []byte
}

func (g *generator) addr() gethcommon.Address { return g.pool[g.Intn(len(g.pool))] }

func (g *generator) word() []byte {
	switch g.Intn(4) {
	case 0:
		word := make([]byte, 32)
		g.Read(word)
		return push(word)
	case 1:
		return push(gethcommon.FromHex("0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"))
	default:
		return asm(g.Intn(260))
	}
}

// program ends in a random way after `steps` balanced snippets.
func (g *generator) program(steps, depth int) (code []byte) {
	for i := 0; i < steps; i++ {
		code = append(code, g.step(depth)...)
	}
	switch g.Intn(12) {
	case 0:
		return append(code, asm(g.Intn(64), g.Intn(64), vm.REVERT)...)
	case 1:
		return append(code, asm(g.addr(), vm.SELFDESTRUCT)...)
	case 2:
		junk := make([]byte, 12)
		g.Read(junk)
		return append(code, junk...)
	case 3:
		return append(code, byte(vm.INVALID))
	case 4:
		return code
	default:
		return append(code, asm(g.Intn(96), g.Intn(64), vm.RETURN)...)
	}
}

func (g *generator) step(depth int) []byte {
	binary := []vm.OpCode{
		vm.ADD, vm.MUL, vm.SUB, vm.DIV, vm.SDIV, vm.MOD, vm.SMOD, vm.EXP, vm.SIGNEXTEND, vm.LT, vm.GT,
		vm.SLT, vm.SGT, vm.EQ, vm.AND, vm.OR, vm.XOR, vm.BYTE, vm.SHL, vm.SHR, vm.SAR,
	}
	env := []vm.OpCode{
		vm.ADDRESS, vm.ORIGIN, vm.CALLER, vm.CALLVALUE, vm.CALLDATASIZE, vm.CODESIZE, vm.GASPRICE,
		vm.RETURNDATASIZE, vm.COINBASE, vm.TIMESTAMP, vm.NUMBER, vm.PREVRANDAO, vm.GASLIMIT, vm.CHAINID,
		vm.SELFBALANCE, vm.BASEFEE, vm.PC, vm.MSIZE, vm.GAS,
	}
	slot := g.Intn(4)
	keep := asm(slot, vm.SSTORE)
	if g.Intn(3) == 0 {
		keep = asm(g.Intn(96), vm.MSTORE)
	}
	if g.input != nil && depth == 0 && g.Intn(3) == 0 {
		return asm(g.callPrecompile(), keep)
	}
	switch g.Intn(13) {
	case 0:
		return asm(g.word(), g.word(), binary[g.Intn(len(binary))], keep)
	case 1:
		return asm(g.word(), g.word(), g.word(), []vm.OpCode{vm.ADDMOD, vm.MULMOD}[g.Intn(2)], keep)
	case 2:
		return asm(env[g.Intn(len(env))], keep)
	case 3, 4:
		return sstore(slot, g.Intn(3))
	case 5:
		return asm(slot, vm.SLOAD, keep)
	case 6:
		op := []vm.OpCode{vm.BALANCE, vm.EXTCODESIZE, vm.EXTCODEHASH}[g.Intn(3)]
		return asm(g.addr(), op, keep)
	case 7:
		n := g.Intn(5)
		var code []byte
		for i := 0; i < n; i++ {
			code = append(code, g.word()...)
		}
		return asm(code, g.Intn(70), g.Intn(40), vm.LOG0+vm.OpCode(n))
	case 8:
		if g.Intn(2) == 0 {
			return asm(g.Intn(40), 0, g.Intn(64), g.addr(), vm.EXTCODECOPY)
		}
		return asm(g.Intn(70), g.Intn(64), vm.KECCAK256, keep)
	case 9:
		if depth > 0 {
			return sstore(slot, 1)
		}
		init := g.program(1+g.Intn(4), depth+1)
		if g.Intn(2) == 0 {
			init = deploy(init)
		}
		op := []vm.OpCode{vm.CREATE, vm.CREATE2}[g.Intn(2)]
		return asm(create(op, init, g.Intn(3), g.Intn(2)), keep)
	case 10:
		return asm(vm.RETURNDATASIZE, 0, 0, vm.RETURNDATACOPY)
	default:
		ops := []vm.OpCode{vm.CALL, vm.CALL, vm.CALLCODE, vm.DELEGATECALL, vm.STATICCALL}
		if g.input != nil {
			ops = ops[:4]
		}
		op := ops[g.Intn(len(ops))]
		value := g.Intn(3) * g.Intn(1_000)
		gas := []int{0, 100, 3_000, 40_000, 200_000, 0xffffff}[g.Intn(6)]
		return asm(call(op, g.addr(), value, gas), keep)
	}
}

// callPrecompile leaves the success flag on the stack.
func (g *generator) callPrecompile() []byte {
	input := g.input()
	size := push([]byte{byte(len(input) >> 8), byte(len(input))})
	op := []vm.OpCode{vm.CALL, vm.CALL, vm.CALLCODE, vm.DELEGATECALL, vm.STATICCALL}[g.Intn(5)]
	code := asm(memory(input), 64, 32, size, 0)
	if op == vm.CALL || op == vm.CALLCODE {
		code = append(code, asm(0)...)
	}
	return asm(code, precompile.PrecompileAddr_FunToken, vm.GAS, op)
}
