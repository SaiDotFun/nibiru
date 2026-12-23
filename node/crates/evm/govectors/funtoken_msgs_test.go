package govectors

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"regexp"
	"testing"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
)

// msgRecord is one Cosmos message of the evm module, which pays store prices
// for the work of its EVM calls.
type msgRecord struct {
	Name    string   `json:"name"`
	TypeURL string   `json:"type_url"`
	Value   hexBytes `json:"value"`
	Sender  string   `json:"sender"`
	msgResult
	Log    string        `json:"log"`
	Data   hexBytes      `json:"data"`
	Events []eventRecord `json:"events"`
	Diff   records       `json:"diff"`
	Before records       `json:"before,omitempty"`
	// Limited holds runs on the same state with less gas.
	Limited []msgResult `json:"limited,omitempty"`
}

type msgResult struct {
	GasLimit  uint64 `json:"gas_limit"`
	GasUsed   uint64 `json:"gas_used"`
	Codespace string `json:"codespace,omitempty"`
	Code      uint32 `json:"code,omitempty"`
}

type msgFile struct {
	Block      block           `json:"block"`
	BlockHash  gethcommon.Hash `json:"block_hash"`
	Proposer   hexBytes        `json:"proposer"`
	TxIndex    uint64          `json:"tx_index"`
	LogCount   uint64          `json:"log_count"`
	State      records         `json:"state"`
	StartDelta string          `json:"start_delta"`
	Msgs       []msgRecord     `json:"msgs"`
}

type msgRecorder struct {
	*runner
	rng   *rand.Rand
	file  msgFile
	wnibi gethcommon.Address
}

// newMsgRecorder deploys WNIBI and gives alice and bob NIBI and ucoin.
func newMsgRecorder(t *testing.T, rng *rand.Rand) *msgRecorder {
	r := &msgRecorder{runner: newRunner(t, "staking", "sudo"), rng: rng}

	// A fixed proposer, as genesis has a random one.
	r.clear("staking")
	validator, err := stakingtypes.NewValidator(
		sdk.ValAddress(bob.Bytes()), ed25519.GenPrivKeyFromSecret([]byte("proposer")).PubKey(),
		stakingtypes.Description{},
	)
	require.NoError(t, err)
	r.deps.App.StakingKeeper.SetValidator(r.ctx, validator)
	require.NoError(t, r.deps.App.StakingKeeper.SetValidatorByConsAddr(r.ctx, validator))
	header := r.ctx.BlockHeader()
	header.ProposerAddress, err = validator.GetConsAddr()
	require.NoError(t, err)
	r.ctx = r.ctx.WithBlockHeader(header)

	bank := r.deps.App.BankKeeper
	require.NoError(t, bank.SetParams(r.ctx, banktypes.DefaultParams()))
	for _, a := range []gethcommon.Address{alice, bob} {
		r.fund(a, nibi(1_000_000))
		r.account(a, 0, nil)
		// Minted NIBI gives the bank a supply, which the creation fee burns.
		coins := sdk.NewCoins(
			sdk.NewCoin("ucoin", sdkmath.NewInt(1_000_000)),
			sdk.NewCoin(evm.EVMBankDenom, sdkmath.NewInt(1_000_000_000_000_000)))
		require.NoError(t, bank.MintCoins(r.ctx, evm.ModuleName, coins))
		require.NoError(t, bank.SendCoinsFromModuleToAccount(r.ctx, evm.ModuleName, a.Bytes(), coins))
	}
	r.metadata("ucoin", 6)
	r.wnibi = r.deploy(embeds.SmartContract_WNIBI)
	params := r.deps.EvmKeeper.GetParams(r.ctx)
	params.CanonicalWnibi = eth.EIP55Addr{Address: r.wnibi}
	require.NoError(t, r.deps.EvmKeeper.SetParams(r.ctx, params))
	return r
}

func (r *msgRecorder) metadata(denom string, exponent uint32) {
	units := []*banktypes.DenomUnit{{Denom: denom}}
	display := denom
	if exponent > 0 {
		display = "big" + denom
		units = append(units, &banktypes.DenomUnit{Denom: display, Exponent: exponent})
	}
	r.deps.App.BankKeeper.SetDenomMetaData(r.ctx, banktypes.Metadata{
		DenomUnits: units, Base: denom, Display: display, Name: "Name of " + denom, Symbol: "SYM",
	})
}

func (r *msgRecorder) deploy(c embeds.CompiledEvmContract, args ...any) gethcommon.Address {
	packed, err := c.ABI.Pack("", args...)
	require.NoError(r.t, err)
	rec := r.run(tx{name: c.Name, from: alice, data: append(append([]byte{}, c.Bytecode...), packed...), gas: plenty})
	require.Empty(r.t, rec.VMError)
	return crypto.CreateAddress(alice, rec.Nonce)
}

func (r *msgRecorder) begin() {
	k := r.deps.EvmKeeper
	hash := crypto.Keccak256Hash([]byte("block"))
	r.ctx = r.ctx.WithHeaderHash(hash[:])
	k.EvmState.BlockTxIndex.Set(r.ctx, 3)
	k.EvmState.BlockLogSize.Set(r.ctx, 5)
	r.cfg = k.GetEVMConfig(r.ctx)
	r.runner.begin()
	r.file = msgFile{
		Block: r.out.Block, BlockHash: hash, Proposer: r.ctx.BlockHeader().ProposerAddress,
		TxIndex: 3, LogCount: 5, State: r.out.State,
		StartDelta: r.deps.App.BankKeeper.WeiBlockDelta(r.ctx).String(),
	}
}

// buildPath is what cosmossdk.io/errors adds to some texts: the source line, by
// its path on the machine that built the binary.
var buildPath = regexp.MustCompile(` \[/[^ \]]+\.go:\d+\]`)

type marshaler interface{ Marshal() ([]byte, error) }

// handle runs a message as baseapp does, on its own branch of the state.
func (r *msgRecorder) handle(msg sdk.Msg, limit uint64) (
	out msgResult, data []byte, events sdk.Events, err error, write func(),
) {
	manager, meter := sdk.NewEventManager(), sdk.NewGasMeter(limit)
	ctx, write := r.ctx.WithGasMeter(meter).
		WithKVGasConfig(storetypes.KVGasConfig()).
		WithTransientKVGasConfig(storetypes.TransientGasConfig()).
		WithEventManager(manager).CacheContext()
	func() {
		defer func() {
			if p := recover(); p != nil {
				if _, ok := p.(storetypes.ErrorOutOfGas); ok {
					err = sdkerrors.ErrOutOfGas
					return
				}
				err = sdkioerrors.Wrap(sdkerrors.ErrPanic, fmt.Sprint(p))
			}
		}()
		if err = msg.ValidateBasic(); err != nil {
			return
		}
		var resp marshaler
		k, wrapped := r.deps.EvmKeeper, sdk.WrapSDKContext(ctx)
		switch m := msg.(type) {
		case *evm.MsgCreateFunToken:
			resp, err = k.CreateFunToken(wrapped, m)
		case *evm.MsgConvertCoinToEvm:
			resp, err = k.ConvertCoinToEvm(wrapped, m)
		case *evm.MsgConvertEvmToCoin:
			resp, err = k.ConvertEvmToCoin(wrapped, m)
		default:
			err = errors.New("unknown message")
		}
		if err == nil {
			data, err = resp.Marshal()
		}
	}()
	out = msgResult{GasLimit: limit, GasUsed: meter.GasConsumed()}
	if err != nil {
		out.Codespace, out.Code, _ = sdkioerrors.ABCIInfo(err, false)
	}
	return out, data, ctx.EventManager().Events(), err, write
}

// send records a message that the sender signed.
func (r *msgRecorder) send(name string, msg sdk.Msg) msgRecord {
	return r.sendLimited(name, msg, 30_000_000)
}

func (r *msgRecorder) sendLimited(name string, msg sdk.Msg, limit uint64) msgRecord {
	before := r.diff()
	value, err := msg.(marshaler).Marshal()
	require.NoError(r.t, err)
	result, data, events, err, write := r.handle(msg, limit)
	rec := msgRecord{
		Name: name, TypeURL: sdk.MsgTypeURL(msg), Value: value,
		Sender: sender(msg), msgResult: result, Data: data, Events: []eventRecord{}, Before: before,
	}
	for range 4 {
		if result.GasUsed < 1_000 {
			break
		}
		less := 1 + uint64(r.rng.Int63n(int64(result.GasUsed)))
		limited, _, _, _, _ := r.handle(msg, less)
		rec.Limited = append(rec.Limited, limited)
	}
	if err != nil {
		rec.Log = buildPath.ReplaceAllString(err.Error(), "")
	} else {
		write()
		rec.Events = recordEvents(events)
	}
	rec.Diff = r.diff()
	r.file.Msgs = append(r.file.Msgs, rec)
	return rec
}

func sender(msg sdk.Msg) string {
	switch m := msg.(type) {
	case *evm.MsgCreateFunToken:
		return m.Sender
	case *evm.MsgConvertCoinToEvm:
		return m.Sender
	case *evm.MsgConvertEvmToCoin:
		return m.Sender
	}
	return ""
}

func (r *msgRecorder) end(path string, large bool) {
	if large || os.Getenv("UPDATE_VECTORS") != "" {
		save(r.t, path, r.file)
		var ok, failed int
		for _, m := range r.file.Msgs {
			if m.Code == 0 {
				ok++
			} else {
				failed++
			}
		}
		r.t.Logf("%d messages succeeded, %d failed", ok, failed)
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(r.t, err)
	got, err := json.Marshal(r.file)
	require.NoError(r.t, err)
	require.Equal(r.t, string(want), string(got)+"\n", "stale, set UPDATE_VECTORS=1")
}

func bech(a gethcommon.Address) string { return sdk.AccAddress(a.Bytes()).String() }

func createFromCoin(from gethcommon.Address, denom string) *evm.MsgCreateFunToken {
	return &evm.MsgCreateFunToken{FromBankDenom: denom, Sender: bech(from)}
}

func createFromToken(from, erc20 gethcommon.Address) *evm.MsgCreateFunToken {
	return &evm.MsgCreateFunToken{FromErc20: &eth.EIP55Addr{Address: erc20}, Sender: bech(from)}
}

func coinToEvm(from, to gethcommon.Address, denom string, amount *big.Int) *evm.MsgConvertCoinToEvm {
	return &evm.MsgConvertCoinToEvm{
		ToEthAddr: eth.EIP55Addr{Address: to}, Sender: bech(from),
		BankCoin: sdk.Coin{Denom: denom, Amount: sdkmath.NewIntFromBigInt(amount)},
	}
}

func evmToCoin(from, erc20 gethcommon.Address, to string, amount *big.Int) *evm.MsgConvertEvmToCoin {
	return &evm.MsgConvertEvmToCoin{
		Sender: bech(from), Erc20Addr: eth.EIP55Addr{Address: erc20}, ToAddr: to,
		Amount: sdkmath.NewIntFromBigInt(amount),
	}
}

func TestFunTokenMsgs(t *testing.T) {
	r := newMsgRecorder(t, rand.New(rand.NewSource(1)))
	r.metadata("uflat", 0)
	r.metadata("uodd", 6)
	bad, _ := r.deps.App.BankKeeper.GetDenomMetaData(r.ctx, "uodd")
	bad.Symbol = " "
	r.deps.App.BankKeeper.SetDenomMetaData(r.ctx, bad)
	token := r.deploy(embeds.SmartContract_TestERC20)
	feeToken := r.deploy(embeds.SmartContract_TestERC20TransferWithFee, "Fee", "FEE")
	slowName := r.deploy(embeds.SmartContract_TestERC20MaliciousName, "Slow", "SLOW", uint8(18))
	slowMove := r.deploy(embeds.SmartContract_TestERC20MaliciousTransfer, "Slow", "SLOW", uint8(18))
	callback := addr(0xf300)
	r.account(callback, 1, busyToken(nil))
	// Its calls send value to a contract that destroys itself while it is created.
	brief := addr(0xf301)
	r.fund(brief, big.NewInt(1_000))
	r.account(brief, 1, busyToken(asm(create(vm.CREATE, asm(vm.CALLER, vm.SELFDESTRUCT), 5, 0), vm.POP)))
	// Transfers of these destroy four contracts, each in a call of its own. The
	// first two receive value after that.
	var levels []gethcommon.Address
	for i, order := range [][]int64{{0, 1, 2, 3}, {3, 2, 1, 0}} {
		at := func(n int) gethcommon.Address { return addr(0xf310 + 16*int64(i) + order[n]) }
		var calls []byte
		for n := range 4 {
			var heir any = vm.CALLER
			if n >= 2 {
				heir = at(n - 2)
			}
			r.fund(at(n), big.NewInt(int64(5+n)))
			// The nonce gives each account a size of its own.
			r.account(at(n), 1<<(14*n), asm(heir, vm.SELFDESTRUCT))
			calls = asm(calls, call(vm.CALL, at(n), 0, 60_000), vm.POP)
		}
		token := addr(0xf302 + int64(i))
		r.account(token, 1, busyToken(onTransfer(calls)))
		levels = append(levels, token)
	}
	// A transfer of the outer token asks the precompile for a balance of the
	// inner one, which reads many slots.
	inner, outer := addr(0xf304), addr(0xf305)
	var reads []byte
	for slot := range 20 {
		reads = asm(reads, 1+slot, vm.SLOAD, vm.POP)
	}
	r.account(inner, 1, busyToken(reads))
	input, err := embeds.SmartContract_FunToken.ABI.Pack("balance", alice, inner)
	require.NoError(t, err)
	r.account(outer, 1, busyToken(onTransfer(asm(memory(input),
		0, 0, len(input), 0, 0, precompile.PrecompileAddr_FunToken, 2_000_000, vm.CALL, vm.POP))))
	r.begin()

	n := big.NewInt
	ok := func(name string, msg sdk.Msg) msgRecord {
		rec := r.send(name, msg)
		require.Empty(t, rec.Log, name)
		return rec
	}
	fails := func(name string, msg sdk.Msg) {
		require.NotEmpty(t, r.send(name, msg).Log, name)
	}

	module := evm.EVM_MODULE_ADDRESS
	coinToken := crypto.CreateAddress(module, r.deps.EvmKeeper.GetAccNonce(r.ctx, module))
	ok("create from coin", createFromCoin(alice, "ucoin"))
	fails("create from coin again", createFromCoin(alice, "ucoin"))
	fails("create without metadata", createFromCoin(alice, "unone"))
	fails("create with blank symbol", createFromCoin(alice, "uodd"))
	fails("create without decimals", createFromCoin(alice, "uflat"))
	flat := createFromCoin(alice, "uflat")
	flat.AllowZeroDecimals = true
	ok("create with zero decimals", flat)
	ok("create from token", createFromToken(bob, token))
	fails("create from token again", createFromToken(bob, token))
	ok("create from fee token", createFromToken(bob, feeToken))
	ok("create from slow token", createFromToken(bob, slowMove))
	ok("create from small token", createFromToken(bob, callback))
	fails("create with slow name", createFromToken(bob, slowName))
	fails("create from no contract", createFromToken(bob, nobody))
	fails("create from module's own token", createFromToken(bob, coinToken))
	fails("create without fee", createFromToken(ghost, slowName))
	fails("create from both", &evm.MsgCreateFunToken{
		FromErc20: &eth.EIP55Addr{Address: token}, FromBankDenom: "ucoin", Sender: bech(alice),
	})
	fails("create from neither", &evm.MsgCreateFunToken{Sender: bech(alice)})
	fails("create with a zero byte", createFromCoin(alice, "a\x00b"))

	ok("coin to token", coinToEvm(alice, bob, "ucoin", n(5_000)))
	ok("coin to token, nothing", coinToEvm(alice, bob, "ucoin", n(0)))
	fails("coin to token, too much", coinToEvm(alice, bob, "ucoin", n(5_000_000)))
	fails("coin to token, unknown", coinToEvm(alice, bob, "unone", n(1)))
	fails("coin to token, no recipient", coinToEvm(alice, gethcommon.Address{}, "ucoin", n(1)))
	fails("coin to token, negative", coinToEvm(alice, bob, "ucoin", n(-1)))
	fails("coin to token, bad denom", coinToEvm(alice, bob, "!", n(1)))
	wasm := coinToEvm(alice, gethcommon.Address{}, "ucoin", n(1))
	wasm.ToWasmAddr = sdk.AccAddress(crypto.Keccak256([]byte("contract"))).String()
	fails("coin to an unregistered contract", wasm)
	short := coinToEvm(alice, gethcommon.Address{}, "ucoin", n(1))
	short.ToWasmAddr = bech(bob)
	fails("coin to a short contract address", short)
	two := coinToEvm(alice, bob, "ucoin", n(1))
	two.ToWasmAddr = wasm.ToWasmAddr
	fails("coin to two recipients", two)

	ok("token back to coin", evmToCoin(bob, coinToken, bech(alice), n(1_200)))
	ok("token back to coin, hex", evmToCoin(bob, coinToken, nobody.Hex(), n(7)))
	fails("token back to coin, too much", evmToCoin(bob, coinToken, bech(alice), n(1_000_000)))
	fails("token back to coin, blocked", evmToCoin(bob, coinToken, bech(module), n(1)))
	fails("token back to coin, nothing", evmToCoin(bob, coinToken, bech(alice), n(0)))
	fails("token back to coin, bad recipient", evmToCoin(bob, coinToken, "nobody", n(1)))
	fails("token back to coin, no token", evmToCoin(bob, gethcommon.Address{}, bech(alice), n(1)))
	fails("unmapped token to coin", evmToCoin(bob, nobody, bech(alice), n(1)))

	denom := func(a gethcommon.Address) string { return "erc20/" + a.Hex() }
	ok("token to coin", evmToCoin(alice, token, bech(alice), n(1_000)))
	ok("token to coin, new account", evmToCoin(alice, token, bech(nobody2), n(3)))
	fails("token to coin, too much", evmToCoin(bob, token, bech(alice), n(1)))
	ok("coin back to token", coinToEvm(alice, bob, denom(token), n(400)))
	fails("coin back to token, nothing", coinToEvm(alice, bob, denom(token), n(0)))
	ok("fee token to coin", evmToCoin(alice, feeToken, bech(alice), n(1_000)))
	ok("coin back to fee token", coinToEvm(alice, bob, denom(feeToken), n(500)))
	fails("slow token to coin", evmToCoin(alice, slowMove, bech(alice), n(5)))
	ok("small token to coin", evmToCoin(alice, callback, bech(alice), n(9)))

	ok("create from brief token", createFromToken(bob, brief))
	used := ok("brief token to coin", evmToCoin(alice, brief, bech(alice), n(9))).GasUsed
	for i := range uint64(12) {
		limit := used * (i + 1) / 13
		rec := r.sendLimited("brief token to coin, less gas", evmToCoin(alice, brief, bech(alice), n(9)), limit)
		require.NotEmpty(t, rec.Log)
	}

	// Out of gas while the four accounts are removed.
	for _, token := range levels {
		ok("create from token with levels", createFromToken(bob, token))
		msg := evmToCoin(alice, token, bech(alice), n(9))
		full, _, _, err, _ := r.handle(msg, 30_000_000)
		require.NoError(t, err)
		for i := range uint64(30) {
			rec := r.sendLimited("levels to coin, less gas", msg, full.GasUsed-1-i*997)
			require.NotEmpty(t, rec.Log)
		}
		ok("levels to coin", msg)
	}

	// Out of gas in the token call of the precompile, among other places.
	ok("create from inner token", createFromToken(bob, inner))
	ok("create from outer token", createFromToken(bob, outer))
	nested := evmToCoin(alice, outer, bech(alice), n(9))
	full, _, _, err, _ := r.handle(nested, 30_000_000)
	require.NoError(t, err)
	for i := range uint64(16) {
		rec := r.sendLimited("outer token to coin, less gas", nested, full.GasUsed*(16-i)/17)
		require.NotEmpty(t, rec.Log)
	}
	ok("outer token to coin", nested)

	fails("token to coin, 21-byte recipient", evmToCoin(alice, token, sdk.AccAddress(make([]byte, 21)).String(), n(1)))

	unibi := evm.EVMBankDenom
	ok("wrap", coinToEvm(alice, bob, unibi, n(2_000_000)))
	fails("wrap to self", coinToEvm(alice, alice, unibi, n(0)))
	fails("wrap nothing", coinToEvm(alice, bob, unibi, n(0)))
	fails("wrap too much", coinToEvm(bob, alice, unibi, nibi(1)))
	ok("unwrap to self", evmToCoin(bob, r.wnibi, bech(bob), n(1_000_000_000_001)))
	ok("unwrap to other", evmToCoin(bob, r.wnibi, bech(nobody), n(700_000_000_005)))
	ok("unwrap a little", evmToCoin(bob, r.wnibi, alice.Hex(), n(1)))
	fails("unwrap too much", evmToCoin(bob, r.wnibi, bech(bob), nibi(5)))

	// Without a contract at the canonical address.
	params := r.deps.EvmKeeper.GetParams(r.ctx)
	params.CanonicalWnibi = eth.EIP55Addr{Address: nobody}
	require.NoError(t, r.deps.EvmKeeper.SetParams(r.ctx, params))
	fails("wrap without a contract", coinToEvm(alice, bob, unibi, n(1)))
	fails("unwrap without a contract", evmToCoin(bob, nobody, bech(bob), n(1)))
	r.end("../testdata/funtoken_msgs.json", false)
}

// On mainnet only the sudo root, a role and governance create mappings.
func TestFunTokenMsgsOnMainnet(t *testing.T) {
	r := newMsgRecorder(t, rand.New(rand.NewSource(2)))
	r.ctx = r.ctx.WithChainID("cataclysm-1")
	root := addr(0xf400)
	gov := gethcommon.BytesToAddress(authtypes.NewModuleAddress("gov"))
	for _, a := range []gethcommon.Address{root, gov} {
		r.fund(a, nibi(1_000_000))
	}
	for _, denom := range []string{"uone", "utwo", "uthree"} {
		r.metadata(denom, 6)
	}
	r.deps.App.SudoKeeper.Sudoers.Set(r.ctx, sudo.Sudoers{
		Root: bech(root), Roles: []sudo.RoleMembers{{Role: sudo.RoleChainParams, Members: []string{bech(bob)}}},
	})
	r.begin()
	require.EqualValues(t, 6900, r.file.Block.EvmChainID)
	require.NotEmpty(t, r.send("not allowed", createFromCoin(alice, "uone")).Log)
	require.Empty(t, r.send("root", createFromCoin(root, "uone")).Log)
	require.Empty(t, r.send("role", createFromCoin(bob, "utwo")).Log)
	require.Empty(t, r.send("governance", createFromCoin(gov, "uthree")).Log)
	r.end("../testdata/funtoken_msgs_mainnet.json", false)
}

// onTransfer runs the code only in a call of transfer, by the size of its input.
func onTransfer(code []byte) []byte {
	head := func(end int) []byte {
		return asm(vm.CALLDATASIZE, 68, vm.EQ, vm.ISZERO, push([]byte{byte(end >> 8), byte(end)}), vm.JUMPI)
	}
	return asm(head(len(head(0))+len(code)), code, vm.JUMPDEST)
}

// busyToken is a token that credits whoever receives a transfer, after it has
// run the prelude. Its name, symbol and decimals come from one answer.
func busyToken(prelude []byte) []byte {
	balance := 0x777
	at := func(n int) []byte { return push([]byte{byte(n >> 8), byte(n)}) }
	word := asm(0, vm.MSTORE, 32, 0, vm.RETURN)
	transfer := asm(balance, vm.SLOAD, 36, vm.CALLDATALOAD, vm.ADD, balance, vm.SSTORE, 1, word)
	balanceOf := asm(vm.JUMPDEST, balance, vm.SLOAD, word)
	text := append(make([]byte, 0, 32), "BUSY"...)
	name := asm(vm.JUMPDEST, 32, 0, vm.MSTORE, 4, 32, vm.MSTORE, push(text[:32]), 64, vm.MSTORE, 96, 0, vm.RETURN)
	head := func(name, balanceOf int) []byte {
		return asm(prelude, vm.CALLDATASIZE, 4, vm.EQ, at(name), vm.JUMPI,
			vm.CALLDATASIZE, 36, vm.EQ, at(balanceOf), vm.JUMPI)
	}
	first := len(head(0, 0)) + len(transfer)
	return asm(head(first+len(balanceOf), first), transfer, balanceOf, name)
}

func TestRandomFunTokenMsgs(t *testing.T) {
	rng, count, path, large := seeded("random_funtoken_msgs", 1, 60)
	r := newMsgRecorder(t, rng)
	r.randomHeader(rng)
	g := randomPool(r.runner, rng)
	r.account(alice, 10, nil) // The pool resets the nonce, and WNIBI has the first address.
	r.metadata("uflat", 0)
	tokens := []gethcommon.Address{
		r.deploy(embeds.SmartContract_TestERC20),
		r.deploy(embeds.SmartContract_TestERC20TransferWithFee, "Fee", "FEE"),
		r.wnibi, nobody,
	}
	for i := range int64(24) {
		var prelude []byte
		for range rng.Intn(3) {
			to := addr(0xc000 + rng.Int63n(poolSize))
			prelude = asm(prelude, call(vm.CALL, to, rng.Intn(2), 5_000+rng.Intn(40_000)), vm.POP)
		}
		token := addr(0xf500 + i)
		r.fund(token, big.NewInt(1_000))
		r.account(token, 1, busyToken(prelude))
		tokens = append(tokens, token)
	}
	r.begin()

	denoms := []string{"ucoin", "uflat", evm.EVMBankDenom, "unone"}
	for i := range int64(2) {
		tokens = append(tokens, crypto.CreateAddress(evm.EVM_MODULE_ADDRESS,
			r.deps.EvmKeeper.GetAccNonce(r.ctx, evm.EVM_MODULE_ADDRESS)+uint64(i)))
	}
	for _, token := range tokens {
		denoms = append(denoms, "erc20/"+token.Hex())
	}
	sent := func(i int, name string, msg sdk.Msg) {
		limit := uint64(30_000_000)
		if rng.Intn(3) == 0 {
			limit = 50_000 + uint64(rng.Int63n(1_500_000))
		}
		r.sendLimited(fmt.Sprintf("random %d, %s", i, name), msg, limit)
	}
	users := []gethcommon.Address{alice, alice, bob, ghost}
	for i := range count {
		from := users[rng.Intn(len(users))]
		token, denom := tokens[rng.Intn(len(tokens))], denoms[rng.Intn(len(denoms))]
		amount := big.NewInt(rng.Int63n([]int64{3, 2_000, 4_000_000, 3_000_000_000_000}[rng.Intn(4)]))
		kind := rng.Intn(5)
		if i < len(tokens)+4 {
			kind = 0 // Mappings first, or most conversions would find none.
		}
		switch kind {
		case 0:
			msg := createFromToken(from, token)
			if i < len(tokens) {
				msg = createFromToken(alice, tokens[i])
			} else if rng.Intn(2) == 0 {
				msg = createFromCoin(from, denom)
			}
			msg.AllowZeroDecimals = rng.Intn(2) == 0
			sent(i, "create", msg)
		case 1, 2:
			sent(i, "to evm", coinToEvm(from, g.addr(), denom, amount))
		default:
			to := g.addr().Hex()
			if rng.Intn(2) == 0 {
				to = bech(users[rng.Intn(len(users))])
			}
			sent(i, "to coin", evmToCoin(from, token, to, amount))
		}
	}
	r.end(path, large)
}
