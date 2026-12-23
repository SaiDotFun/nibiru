package govectors

import (
	"fmt"
	"math/big"
	"math/rand"
	"slices"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/ethereum/go-ethereum/accounts/abi"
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

func TestRandomFunToken(t *testing.T) { random(t, "random_funtoken", 21, 80, randomFunToken) }

// randomFunToken lets generated contracts call the FunToken precompile. Every
// account that can act there holds coins and tokens of each kind.
func randomFunToken(r *runner, rng *rand.Rand, count int) {
	t, bank := r.t, r.deps.App.BankKeeper
	require.NoError(t, bank.SetParams(r.ctx, banktypes.DefaultParams()))
	fun, erc20, self := embeds.SmartContract_FunToken, embeds.SmartContract_TestERC20, precompile.PrecompileAddr_FunToken
	pack := func(c embeds.CompiledEvmContract, method string, args ...any) []byte {
		bz, err := c.ABI.Pack(method, args...)
		require.NoError(t, err)
		return bz
	}
	g := randomPool(r, rng)
	module := evm.EVM_MODULE_ADDRESS
	coinToken := crypto.CreateAddress(module, 1_000)
	aliceNonce := r.deps.EvmKeeper.GetAccNonce(r.ctx, alice)
	token, feeToken := crypto.CreateAddress(alice, aliceNonce), crypto.CreateAddress(alice, aliceNonce+1)
	require.NoError(t, r.deps.EvmKeeper.FunTokens.SafeInsert(r.ctx, coinToken, "ucoin", true))
	require.NoError(t, r.deps.EvmKeeper.FunTokens.SafeInsert(r.ctx, token, "utoken", false))
	require.NoError(t, r.deps.EvmKeeper.FunTokens.SafeInsert(r.ctx, feeToken, "ufee", false))

	// Tokens whose answers are odd texts.
	odd := []byte(strings.Join(oddBytes, ""))
	reason, err := abi.Arguments{{Type: abi.Type{T: abi.StringTy}}}.Pack(string(odd))
	require.NoError(t, err)
	oddOutput, oddRevert := addr(0xd001), addr(0xd002)
	r.account(oddOutput, 1, answers(vm.RETURN, odd))
	r.account(oddRevert, 1, answers(vm.REVERT, append([]byte{0x08, 0xc3, 0x79, 0xa0}, reason...)))
	require.NoError(t, r.deps.EvmKeeper.FunTokens.SafeInsert(r.ctx, oddOutput, "uoutput", false))
	require.NoError(t, r.deps.EvmKeeper.FunTokens.SafeInsert(r.ctx, oddRevert, "urevert", false))

	holders := []gethcommon.Address{alice, bob, ghost}
	for i := range int64(poolSize) {
		holders = append(holders, addr(0xc000+i))
	}
	text := func() string {
		a := g.addr()
		if g.Intn(6) == 0 {
			texts := malformedAddresses(r, a)
			return texts[g.Intn(len(texts))]
		}
		switch g.Intn(12) {
		case 0:
			return "nobody"
		case 1, 2, 3, 4:
			return a.Hex()
		default:
			return sdk.AccAddress(a.Bytes()).String()
		}
	}
	amount := func() *big.Int {
		if g.Intn(15) == 0 {
			return new(big.Int)
		}
		return big.NewInt(1 + g.Int63n(40))
	}
	tokens := []gethcommon.Address{coinToken, coinToken, token, token, feeToken, nobody, oddOutput, oddRevert}
	g.input = func() (input []byte) {
		erc20 := tokens[g.Intn(len(tokens))]
		denom := []string{"ucoin", "ucoin", "utoken", "unone"}[g.Intn(4)]
		if g.Intn(8) == 0 {
			denoms := malformedDenoms()
			denom = denoms[g.Intn(len(denoms))]
		}
		switch g.Intn(10) {
		case 0:
			input = pack(fun, "balance", g.addr(), erc20)
		case 1:
			input = pack(fun, "bankBalance", g.addr(), denom)
		case 2:
			input = pack(fun, "whoAmI", text())
		case 3:
			input = pack(fun, "getErc20Address", denom)
		case 4, 5, 6:
			input = pack(fun, "sendToBank", erc20, amount(), text())
		case 7, 8:
			input = pack(fun, "sendToEvm", denom, amount(), text())
		default:
			if denom == "unone" {
				denom = "unibi"
			}
			input = pack(fun, "bankMsgSend", text(), denom, amount())
		}
		if g.Intn(25) == 0 {
			input = input[:g.Intn(len(input))]
		}
		return input
	}

	// Set everything up with real calls that are not recorded.
	setup := func(from gethcommon.Address, to *gethcommon.Address, data []byte) {
		rec := r.run(tx{name: "setup", from: from, to: to, data: data, gas: plenty})
		require.Empty(t, rec.VMError)
	}
	deployed := func(c embeds.CompiledEvmContract, args ...any) []byte {
		return append(slices.Clone(c.Bytecode), pack(c, "", args...)...)
	}
	// The module has made many calls before.
	r.deps.App.AccountKeeper.GetModuleAccount(r.ctx, evm.ModuleName) // creates it
	acc := r.deps.EvmKeeper.GetAccount(r.ctx, module)
	acc.Nonce = 1_000
	require.NoError(t, r.deps.EvmKeeper.SetAccount(r.ctx, module, *acc))
	setup(module, nil, deployed(embeds.SmartContract_ERC20MinterWithMetadataUpdates, "Coin", "COIN", uint8(6)))
	setup(alice, nil, deployed(erc20))
	setup(alice, nil, deployed(embeds.SmartContract_TestERC20TransferWithFee, "Fee", "FEE"))
	coins := sdk.NewCoins(sdk.NewCoin("ucoin", sdkmath.NewInt(1_000_000)))
	million := big.NewInt(1_000_000)
	for i, a := range holders {
		r.fund(a, nibi(1))
		require.NoError(t, bank.MintCoins(r.ctx, evm.ModuleName, coins.Add(coins...)))
		require.NoError(t, bank.SendCoinsFromModuleToAccount(r.ctx, evm.ModuleName, alice.Bytes(), coins))
		require.NoError(t, bank.SendCoinsFromModuleToAccount(r.ctx, evm.ModuleName, a.Bytes(), coins))
		setup(alice, &self, pack(fun, "sendToEvm", "ucoin", million, a.Hex()))
		setup(alice, &self, pack(fun, "sendToBank", token, million, a.Hex()))
		if a != alice {
			setup(alice, &token, pack(erc20, "transfer", a, million))
			if i < 12 {
				setup(alice, &feeToken, pack(erc20, "transfer", a, big.NewInt(60)))
			}
		}
	}
	// The pool's first programs were made without precompile calls.
	for i := range int64(poolSize) {
		a := addr(0xc000 + i)
		r.account(a, 1, g.program(4+rng.Intn(16), 0))
	}
	r.out.Txs = nil
	r.begin()
	// Every odd text once in every method that takes one.
	one := big.NewInt(1)
	each := func(kind string, i int, inputs ...[]byte) {
		for j, data := range inputs {
			r.run(tx{name: fmt.Sprintf("%s %d %d", kind, i, j), from: alice, to: &self, data: data, gas: plenty})
		}
	}
	for i, s := range malformedAddresses(r, bob) {
		each("address", i, pack(fun, "whoAmI", s), pack(fun, "sendToBank", token, one, s),
			pack(fun, "sendToEvm", "ucoin", one, s), pack(fun, "bankMsgSend", s, "ucoin", one))
	}
	for i, s := range malformedDenoms() {
		each("denom", i, pack(fun, "getErc20Address", s), pack(fun, "sendToEvm", s, one, bob.Hex()),
			pack(fun, "bankMsgSend", bob.Hex(), s, one), pack(fun, "bankBalance", bob, s))
	}
	for i, a := range []gethcommon.Address{oddOutput, oddRevert} {
		each("token", i, pack(fun, "balance", bob, a), pack(fun, "sendToBank", a, one, bob.Hex()))
	}
	for i := range count {
		in := g.message()
		in.name = fmt.Sprintf("random %d", i)
		in.from = holders[rng.Intn(3)]
		in.gas = 1_000_000 + uint64(rng.Intn(4_000_000))
		if rng.Intn(3) == 0 {
			in.to, in.data, in.value = &self, g.input(), nil
		}
		r.run(in)
	}
}
