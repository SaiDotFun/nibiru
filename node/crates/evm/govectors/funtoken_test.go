package govectors

import (
	"fmt"
	"math/big"
	"slices"
	"testing"

	sdkmath "cosmossdk.io/math"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
)

const plenty = 5_000_000

// forwarder passes its input to a precompile with the given opcode.
// It stores the success flag and the gas left, then returns the output, or
// reverts with it.
func forwarder(to gethcommon.Address, op, end vm.OpCode) []byte {
	code := asm(vm.CALLDATASIZE, 0, 0, vm.CALLDATACOPY, 0, 0, vm.CALLDATASIZE, 0)
	if op == vm.CALL || op == vm.CALLCODE {
		code = append(code, asm(vm.CALLVALUE)...)
	}
	return asm(code, to, vm.GAS, op, 1, vm.SSTORE, vm.GAS, 2, vm.SSTORE,
		vm.RETURNDATASIZE, 0, 0, vm.RETURNDATACOPY, vm.RETURNDATASIZE, 0, end)
}

func TestFunToken(t *testing.T) {
	r := newRunner(t)
	bank := r.deps.App.BankKeeper
	require.NoError(t, bank.SetParams(r.ctx, banktypes.DefaultParams()))
	r.fund(alice, nibi(1_000))
	r.account(alice, 0, nil)
	r.fund(bob, nibi(1))
	r.account(bob, 0, nil)
	coins := sdk.NewCoins(
		sdk.NewCoin("ucoin", sdkmath.NewInt(1_000_000)))
	require.NoError(t, bank.MintCoins(r.ctx, evm.ModuleName, coins))
	require.NoError(t, bank.SendCoinsFromModuleToAccount(r.ctx, evm.ModuleName, alice.Bytes(), coins))

	module := evm.EVM_MODULE_ADDRESS
	nonce := uint64(0)
	next := func() gethcommon.Address {
		nonce++
		return crypto.CreateAddress(alice, nonce-1)
	}
	coinToken := crypto.CreateAddress(module, r.deps.EvmKeeper.GetAccNonce(r.ctx, module))
	token, feeToken, slowToken := next(), next(), next()
	for _, m := range []struct {
		erc20    gethcommon.Address
		denom    string
		fromCoin bool
	}{
		{coinToken, "ucoin", true}, {token, "utoken", false}, {feeToken, "ufee", false}, {slowToken, "uslow", false},
	} {
		require.NoError(t, r.deps.EvmKeeper.FunTokens.SafeInsert(r.ctx, m.erc20, m.denom, m.fromCoin))
	}
	raw := map[string]gethcommon.Address{}
	for i, f := range []struct {
		name string
		code []byte
	}{
		{"call", forwarder(precompile.PrecompileAddr_FunToken, vm.CALL, vm.RETURN)},
		{"call then revert", forwarder(precompile.PrecompileAddr_FunToken, vm.CALL, vm.REVERT)},
		{"static", forwarder(precompile.PrecompileAddr_FunToken, vm.STATICCALL, vm.RETURN)},
		{"delegate", forwarder(precompile.PrecompileAddr_FunToken, vm.DELEGATECALL, vm.RETURN)},
		{"callcode", forwarder(precompile.PrecompileAddr_FunToken, vm.CALLCODE, vm.RETURN)},
	} {
		raw[f.name] = addr(0xf000 + int64(i))
		r.account(raw[f.name], 1, f.code)
		require.NoError(t, bank.SendCoins(r.ctx, alice.Bytes(), raw[f.name].Bytes(),
			sdk.NewCoins(sdk.NewCoin("ucoin", sdkmath.NewInt(1_000)))))
	}
	// Calls the forwarder that reverts, swallows the failure, and returns.
	catcher, boundless := addr(0xf100), addr(0xf101)
	r.account(catcher, 1, asm(vm.CALLDATASIZE, 0, 0, vm.CALLDATACOPY,
		0, 0, vm.CALLDATASIZE, 0, 0, raw["call then revert"], vm.GAS, vm.CALL, 1, vm.SSTORE,
		0, 0, vm.CALLDATASIZE, 0, 0, raw["call"], vm.GAS, vm.CALL, 2, vm.SSTORE))

	// balanceOf returns slot 0. transfer returns true and sets the slot to the
	// amount if it was zero, or else to zero.
	r.account(boundless, 1, asm(36, vm.CALLDATALOAD, dup(1), push([]byte{16}), vm.JUMPI,
		vm.POP, 0, vm.SLOAD, 0, vm.MSTORE, 32, 0, vm.RETURN,
		vm.JUMPDEST, 0, vm.SLOAD, vm.ISZERO, vm.MUL, 0, vm.SSTORE, 1, 0, vm.MSTORE, 32, 0, vm.RETURN))
	require.NoError(t, r.deps.EvmKeeper.FunTokens.SafeInsert(r.ctx, boundless, "uboundless", false))

	// Without input it clears slot 5, which gives a refund, and asks for a
	// balance. That calls it again, now with input, and restores the slot.
	refunder := addr(0xf102)
	ask, err := embeds.SmartContract_FunToken.ABI.Pack("balance", bob, refunder)
	require.NoError(t, err)
	refund := func(again, input int) []byte {
		return asm(vm.CALLDATASIZE, again, vm.JUMPI, 0, 5, vm.SSTORE,
			len(ask), input, 0, vm.CODECOPY,
			0, 0, len(ask), 0, 0, precompile.PrecompileAddr_FunToken, vm.GAS, vm.CALL, vm.STOP)
	}
	restore := asm(vm.JUMPDEST, 1, 5, vm.SSTORE, 1, 0, vm.MSTORE, 32, 0, vm.RETURN)
	again := len(refund(1, 1))
	r.account(refunder, 1, append(append(refund(again, again+len(restore)), restore...), ask...))
	r.deps.EvmKeeper.SetState(r.ctx, refunder, gethcommon.BigToHash(big.NewInt(5)), gethcommon.BigToHash(big.NewInt(1)).Bytes())
	require.NoError(t, r.deps.EvmKeeper.FunTokens.SafeInsert(r.ctx, refunder, "urefund", false))

	r.begin()

	deploy := func(name string, from gethcommon.Address, c embeds.CompiledEvmContract, args ...any) {
		packed, err := c.ABI.Pack("", args...)
		require.NoError(t, err)
		rec := r.run(tx{name: "deploy " + name, from: from, data: append(slices.Clone(c.Bytecode), packed...), gas: plenty})
		require.Empty(t, rec.VMError, name)
	}
	pack := func(c embeds.CompiledEvmContract, method string, args ...any) []byte {
		bz, err := c.ABI.Pack(method, args...)
		require.NoError(t, err)
		return bz
	}
	send := func(name string, to gethcommon.Address, data []byte) txRecord {
		return r.run(tx{name: name, from: alice, to: &to, data: data, gas: plenty})
	}
	must := func(rec txRecord) { require.Empty(t, rec.VMError, rec.Name) }
	n := big.NewInt
	fun, self := embeds.SmartContract_FunToken, precompile.PrecompileAddr_FunToken
	bech := func(a gethcommon.Address) string { return sdk.AccAddress(a.Bytes()).String() }

	deploy("coin token", module, embeds.SmartContract_ERC20MinterWithMetadataUpdates, "Coin", "COIN", uint8(6))
	deploy("token", alice, embeds.SmartContract_TestERC20)
	deploy("fee token", alice, embeds.SmartContract_TestERC20TransferWithFee, "Fee", "FEE")
	deploy("slow token", alice, embeds.SmartContract_TestERC20MaliciousTransfer, "Slow", "SLOW", uint8(18))

	must(send("coin to token", self, pack(fun, "sendToEvm", "ucoin", n(5_000), alice.Hex())))
	must(send("coin to token, bech32", self, pack(fun, "sendToEvm", "ucoin", n(70), bech(bob))))
	must(send("token back to coin", self, pack(fun, "sendToBank", coinToken, n(1_200), bech(bob))))
	must(send("token to coin", self, pack(fun, "sendToBank", token, n(1_000), bech(alice))))
	must(send("coin back to token", self, pack(fun, "sendToEvm", "utoken", n(400), nobody.Hex())))
	must(send("fee token to coin", self, pack(fun, "sendToBank", feeToken, n(100), bech(alice))))
	must(send("coin back to fee token", self, pack(fun, "sendToEvm", "ufee", n(50), bob.Hex())))
	must(send("bank send", self, pack(fun, "bankMsgSend", bech(nobody2), "ucoin", n(9))))
	must(send("bank send of nibi", self, pack(fun, "bankMsgSend", bob.Hex(), "unibi", n(3))))

	reads := map[string][]byte{
		"balance":           pack(fun, "balance", alice, coinToken),
		"balance, token":    pack(fun, "balance", bob, token),
		"bank balance":      pack(fun, "bankBalance", alice, "ucoin"),
		"who am i, hex":     pack(fun, "whoAmI", alice.Hex()),
		"who am i, bech32":  pack(fun, "whoAmI", bech(bob)),
		"token of denom":    pack(fun, "getErc20Address", "ucoin"),
		"unknown denom":     pack(fun, "getErc20Address", "unone"),
		"bad denom":         pack(fun, "getErc20Address", "!"),
		"bad denom parts":   pack(fun, "getErc20Address", "a/!/b"),
		"bank bad denom":    pack(fun, "bankBalance", alice, "!"),
		"unmapped token":    pack(fun, "balance", alice, nobody),
		"who am i, invalid": pack(fun, "whoAmI", "nobody"),
	}
	writes := map[string][]byte{
		"unmapped token":       pack(fun, "sendToBank", nobody, n(1), bech(bob)),
		"no amount":            pack(fun, "sendToBank", token, n(0), bech(bob)),
		"bad recipient":        pack(fun, "sendToBank", token, n(1), "nobody"),
		"beyond token balance": pack(fun, "sendToBank", coinToken, nibi(1), bech(bob)),
		"slow token":           pack(fun, "sendToBank", slowToken, n(5), bech(bob)),
		"evm, unmapped denom":  pack(fun, "sendToEvm", "unone", n(1), bob.Hex()),
		"evm, no amount":       pack(fun, "sendToEvm", "ucoin", n(0), bob.Hex()),
		"evm, bad recipient":   pack(fun, "sendToEvm", "ucoin", n(1), "nobody"),
		"evm, zero recipient":  pack(fun, "sendToEvm", "ucoin", n(1), gethcommon.Address{}.Hex()),
		"send, bad recipient":  pack(fun, "bankMsgSend", "nobody", "ucoin", n(1)),
		"send, bad denom":      pack(fun, "bankMsgSend", bob.Hex(), "!", n(1)),
		"evm, normal":          pack(fun, "sendToEvm", "ucoin", n(11), bob.Hex()),
		"send, normal":         pack(fun, "bankMsgSend", bob.Hex(), "ucoin", n(7)),
	}
	send2 := pack(fun, "bankMsgSend", bob.Hex(), "ucoin", n(7))
	malformed := map[string][]byte{
		"empty":          {},
		"three bytes":    {1, 2, 3},
		"unknown method": {1, 2, 3, 4, 5},
		"no arguments":   send2[:4],
		"cut short":      send2[:40],
		"cut in a tail":  send2[:len(send2)-64],
		"far offset":     append(slices.Clone(send2[:4]), slices.Concat(gethcommon.MaxHash[:], send2[36:])...),
		"shared tails":   append(slices.Clone(send2[:4]), slices.Concat(send2[36:68], send2[36:])...),
	}
	each := func(group string, inputs map[string][]byte, to func(string, []byte)) {
		names := make([]string, 0, len(inputs))
		for name := range inputs {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			to(group+": "+name, inputs[name])
		}
	}
	for _, inputs := range []map[string][]byte{reads, writes, malformed} {
		each("direct", inputs, func(name string, data []byte) { send(name, self, data) })
		for _, how := range []string{"call", "delegate"} {
			each(how, inputs, func(name string, data []byte) { send(name, raw[how], data) })
		}
	}
	// Each round brings nearly 2^256 of one denom to bank, so the second one
	// passes the largest amount. A direct transfer resets the token.
	most := new(big.Int).Sub(new(big.Int).Lsh(n(1), 256), n(2))
	reset := pack(embeds.SmartContract_TestERC20, "transfer", bob, n(1))
	for _, to := range []gethcommon.Address{self, self, raw["call"], catcher} {
		send("boundless token", to, pack(fun, "sendToBank", boundless, most, bech(bob)))
		send("boundless token, reset", boundless, reset)
	}
	each("static", reads, func(name string, data []byte) { send(name, raw["static"], data) })
	each("static", writes, func(name string, data []byte) { send(name, raw["static"], data) })
	each("callcode", writes, func(name string, data []byte) { send(name, raw["callcode"], data) })
	each("undone", writes, func(name string, data []byte) { send(name, raw["call then revert"], data) })
	each("undone, then done", writes, func(name string, data []byte) { send(name, catcher, data) })
	for _, name := range []string{"balance", "bank balance"} {
		r.run(tx{name: "value: " + name, from: alice, to: &self, data: reads[name], value: n(1), gas: plenty})
	}
	r.run(tx{name: "value: send", from: alice, to: &self, data: writes["send, normal"], value: n(1), gas: plenty})
	toBank := pack(fun, "sendToBank", token, n(5), bech(bob))
	for gas := uint64(80_000); gas <= 200_000; gas += 10_000 {
		r.run(tx{name: fmt.Sprintf("gas %d: to bank", gas), from: alice, to: &self, data: toBank, gas: gas})
		r.run(tx{name: fmt.Sprintf("gas %d: to evm", gas), from: alice, to: &self, data: writes["evm, normal"], gas: gas})
	}

	nonce = r.deps.EvmKeeper.GetAccNonce(r.ctx, alice)
	contracts := []struct {
		name string
		c    embeds.CompiledEvmContract
		args []any
	}{
		{"native send", embeds.SmartContract_TestNativeSendThenPrecompileSendJson, []any{token}},
		{"self call", embeds.SmartContract_TestPrecompileSelfCallRevert, []any{token}},
		{"transfer first", embeds.SmartContract_TestERC20TransferThenPrecompileSend, []any{token}},
		{"transfer after", embeds.SmartContract_TestPrecompileSendToBankThenERC20Transfer, []any{token, bech(bob)}},
		{"local gas", embeds.SmartContract_TestFunTokenPrecompileLocalGas, []any{token}},
		{"delegate", embeds.SmartContract_TestDelegatePrecompile, nil},
		{"callback", embeds.SmartContract_TestCallbackCaller, nil},
	}
	at := map[string]gethcommon.Address{}
	for _, c := range contracts {
		at[c.name] = next()
		deploy(c.name, alice, c.c, c.args...)
	}
	for _, c := range contracts {
		a := at[c.name]
		must(send("tokens for "+c.name, token, pack(embeds.SmartContract_TestERC20, "transfer", a, n(10_000))))
		r.run(tx{name: "nibi for " + c.name, from: alice, to: &a, value: nibi(1)})
	}
	wei := n(1_500_000_000_000)
	use := func(name string, c embeds.CompiledEvmContract, method string, args ...any) {
		send(name+"."+method, at[name], pack(c, method, args...))
	}
	use("native send", contracts[0].c, "nativeSendThenPrecompileSend", bob, wei, bech(bob), n(10))
	use("native send", contracts[0].c, "justPrecompileSend", bech(bob), n(10))
	r.run(tx{name: "nibi in", from: alice, to: ptr(at["self call"]), value: nibi(1)})
	use("self call", contracts[1].c, "selfCallTransferFunds", bob, wei, bech(bob), n(10))
	use("self call", contracts[1].c, "transferFunds", bob, wei, bech(bob), n(10))
	use("transfer first", contracts[2].c, "erc20TransferThenPrecompileSend", bob, n(10), bech(bob), n(9))
	use("transfer after", contracts[3].c, "attack")
	use("local gas", contracts[4].c, "callBankSend", n(5), bech(bob))
	for _, gas := range []int64{100_000, 200_000} {
		use("local gas", contracts[4].c, "callBankSendLocalGas", n(5), bech(bob), n(gas))
	}
	d := contracts[5].c
	use("delegate", d, "sendToBank", token, n(5), bech(bob))
	use("delegate", d, "sendToEvm", "ucoin", n(5), bob.Hex())
	use("delegate", d, "bankMsgSend", bob.Hex(), "ucoin", n(5))
	use("delegate", d, "sendToBankThroughCallback", at["callback"], token, n(5), bech(bob))

	// The module's account record grows by a byte or more when its first call,
	// or its 128th, raises the sequence.
	for _, sequence := range []uint64{0, 126, 127, 16_383} {
		for _, c := range []struct {
			name string
			args []any
		}{
			{"sendToEvm", []any{"ucoin", big.NewInt(3), bob.Hex()}},
			{"sendToEvm", []any{"utoken", big.NewInt(3), bob.Hex()}},
			{"sendToBank", []any{coinToken, big.NewInt(3), bob.Hex()}},
			{"sendToBank", []any{token, big.NewInt(3), bob.Hex()}},
		} {
			acc := r.deps.EvmKeeper.GetAccount(r.ctx, module)
			acc.Nonce = sequence
			require.NoError(t, r.deps.EvmKeeper.SetAccount(r.ctx, module, *acc))
			before := r.diff()
			input, err := fun.ABI.Pack(c.name, c.args...)
			require.NoError(t, err)
			r.run(tx{name: fmt.Sprintf("module sequence %d: %s %v", sequence, c.name, c.args[0]),
				from: alice, to: &self, data: input, gas: plenty})
			r.out.Txs[len(r.out.Txs)-1].Before = before
		}
	}
	r.run(tx{name: "refund taken back in a nested call", from: alice, to: &refunder, gas: plenty})
	r.saveOrCompare("../testdata/funtoken.json")
}

func ptr(a gethcommon.Address) *gethcommon.Address { return &a }
