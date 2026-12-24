package precompile_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"math/big"
	"math/rand"
	"slices"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/evmstate"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// asm builds EVM code. Data goes after the code.
type asm struct {
	code []byte
	data []byte
	refs []int // positions of 2-byte data offsets to fix up
}

func (a *asm) op(ops ...vm.OpCode) {
	for _, o := range ops {
		a.code = append(a.code, byte(o))
	}
}

func (a *asm) push(n uint64) {
	a.op(vm.PUSH4)
	a.code = binary.BigEndian.AppendUint32(a.code, uint32(n))
}

func (a *asm) pushAddr(addr gethcommon.Address) {
	a.op(vm.PUSH20)
	a.code = append(a.code, addr[:]...)
}

// load copies "data" to memory address 0.
func (a *asm) load(data []byte) {
	a.push(uint64(len(data)))
	a.op(vm.PUSH2)
	a.refs = append(a.refs, len(a.code))
	a.code = binary.BigEndian.AppendUint16(a.code, uint16(len(a.data)))
	a.push(0)
	a.op(vm.CODECOPY)
	a.data = append(a.data, data...)
}

// logTop emits the top of the stack as a log topic.
func (a *asm) logTop() {
	a.push(0)
	a.push(0)
	a.op(vm.LOG1)
}

// call runs "op" on "to" with "n" bytes of memory as input. It logs whether the
// call worked and the hash of the returned data.
func (a *asm) call(op vm.OpCode, to gethcommon.Address, value, n uint64) {
	a.push(0)
	a.push(0)
	a.push(n)
	a.push(0)
	if op == vm.CALL {
		a.push(value)
	}
	a.pushAddr(to)
	a.op(vm.GAS, op)
	a.logTop()
	a.op(vm.RETURNDATASIZE)
	a.push(0)
	a.push(0)
	a.op(vm.RETURNDATACOPY, vm.RETURNDATASIZE)
	a.push(0)
	a.op(vm.KECCAK256)
	a.logTop()
}

func (a *asm) bytes() []byte {
	for _, ref := range a.refs {
		off := binary.BigEndian.Uint16(a.code[ref:])
		binary.BigEndian.PutUint16(a.code[ref:], off+uint16(len(a.code)))
	}
	return append(append([]byte{}, a.code...), a.data...)
}

func nodeAddr(i int) gethcommon.Address {
	return gethcommon.BigToAddress(big.NewInt(int64(0x10000 + i)))
}

type treeConfig struct {
	precompiles bool
	nested      bool // mostly send the token, whose code calls precompiles again
	coinDenom   string
	coinERC20   gethcommon.Address // made from a bank coin
	token       gethcommon.Address // generated ERC20 with its own code
	recipient   string
}

// randomNode generates the code of contract "i". It only calls contracts with a
// higher number, precompiles, and through them the token.
func randomNode(t *testing.T, r *rand.Rand, cfg treeConfig, i, numNodes int, isToken bool) []byte {
	a := new(asm)
	for range 3 + r.Intn(6) {
		switch op := r.Intn(14); {
		case op < 3:
			a.push(uint64(r.Intn(4)))
			a.push(uint64(r.Intn(6)))
			a.op(vm.SSTORE)
		case op < 5:
			a.push(uint64(r.Intn(6)))
			a.op(vm.SLOAD)
			a.logTop()
		case op == 5:
			a.pushAddr(nodeAddr(r.Intn(numNodes)))
			a.op([]vm.OpCode{vm.BALANCE, vm.EXTCODEHASH, vm.EXTCODESIZE}[r.Intn(3)])
			a.logTop()
		case op == 6: // create a contract that writes one slot
			a.load(gethcommon.FromHex("6001600155" + "5f5ff3"))
			a.push(8)
			a.push(0)
			a.push(uint64(r.Intn(3)))
			a.op(vm.CREATE)
			a.logTop()
		case op < 11 && i+1 < numNodes:
			child := nodeAddr(i + 1 + r.Intn(min(3, numNodes-i-1)))
			kind := []vm.OpCode{vm.CALL, vm.CALL, vm.CALL, vm.DELEGATECALL, vm.STATICCALL}[r.Intn(5)]
			a.call(kind, child, uint64(r.Intn(3)), 0)
		case cfg.precompiles:
			amount := big.NewInt(int64(r.Intn(4))) // 0 fails
			erc20 := cfg.coinERC20
			if r.Intn(2) == 0 {
				erc20 = cfg.token
			}
			if cfg.nested && r.Intn(4) > 0 {
				erc20, amount = cfg.token, big.NewInt(1)
			}
			me := nodeAddr(i)
			var args []any
			method := []string{"sendToBank", "sendToBank", "sendToEvm", "bankMsgSend", "balance", "bankBalance"}[r.Intn(6)]
			if cfg.nested && r.Intn(2) == 0 {
				method = "sendToBank"
			}
			switch method {
			case "sendToBank":
				args = []any{erc20, amount, cfg.recipient}
			case "sendToEvm":
				args = []any{[]string{cfg.coinDenom, "erc20/token"}[r.Intn(2)], amount, me.Hex()}
			case "bankMsgSend":
				args = []any{cfg.recipient, cfg.coinDenom, amount}
			case "balance":
				args = []any{me, erc20}
			case "bankBalance":
				args = []any{me, cfg.coinDenom}
			}
			input, err := embeds.SmartContract_FunToken.ABI.Pack(method, args...)
			require.NoError(t, err)
			a.load(input)
			kind := []vm.OpCode{vm.CALL, vm.CALL, vm.CALL, vm.STATICCALL}[r.Intn(4)]
			a.call(kind, precompile.PrecompileAddr_FunToken, 0, uint64(len(input)))
		}
	}
	if isToken {
		// transfer returns true. Any other method returns a counter that goes
		// up by one, so a transfer looks like it moved one token.
		a.push(0)
		a.op(vm.CALLDATALOAD)
		a.push(0xe0)
		a.op(vm.SHR)
		a.push(0xa9059cbb)
		a.op(vm.EQ, vm.PUSH2)
		jump := len(a.code)
		a.code = append(a.code, 0, 0)
		a.op(vm.JUMPI)
		a.push(99)
		a.op(vm.SLOAD)
		a.push(1)
		a.op(vm.ADD, vm.DUP1)
		a.push(99)
		a.op(vm.SSTORE)
		a.push(0)
		a.op(vm.MSTORE)
		a.push(32)
		a.push(0)
		a.op(vm.RETURN)
		binary.BigEndian.PutUint16(a.code[jump:], uint16(len(a.code)))
		a.op(vm.JUMPDEST)
		a.push(1)
		a.push(0)
		a.op(vm.MSTORE)
		a.push(32)
		a.push(0)
		a.op(vm.RETURN)
		return a.bytes()
	}
	switch end := r.Intn(12); {
	case end < 3 && i > 0:
		a.push(uint64(r.Intn(64)))
		a.push(0)
		a.op(vm.REVERT)
	case end == 3 && i > 0:
		a.op(vm.INVALID)
	case end == 4:
		a.pushAddr(nodeAddr(r.Intn(numNodes)))
		a.op(vm.SELFDESTRUCT)
	default:
		a.op(vm.STOP)
	}
	return a.bytes()
}

// Snapshots that share a store layer must give the same results as one layer per
// snapshot: return data, gas, logs, events and every key in every store.
func TestFlatSnapshotsMatchLayers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cfg      treeConfig
		numSeeds int64
	}{
		{"no precompiles", treeConfig{}, 500},
		{"precompiles", treeConfig{precompiles: true}, 500},
		{"nested precompiles", treeConfig{precompiles: true, nested: true}, 500},
	} {
		t.Run(tc.name, func(t *testing.T) { testFlatSnapshots(t, tc.cfg, tc.numSeeds) })
	}
}

// setupTreeState creates the tokens and funds the addresses of the contracts.
func setupTreeState(t *testing.T, deps evmtest.TestDeps, cfg treeConfig, numNodes int) treeConfig {
	s := new(suite.Suite)
	s.SetT(t)
	funtoken := evmtest.CreateFunTokenForBankCoin(deps, "coin", s)
	cfg.coinDenom, cfg.coinERC20 = "coin", funtoken.Erc20Addr.Address
	cfg.token = nodeAddr(1000)
	cfg.recipient = evmtest.NewEthPrivAcc().NibiruAddr.String()
	require.NoError(t, deps.EvmKeeper.FunTokens.SafeInsert(deps.Ctx(), cfg.token, "erc20/token", false))
	coins := sdk.NewCoins(sdk.NewInt64Coin("coin", 1000), sdk.NewInt64Coin("unibi", 1000))
	for i := range numNodes {
		addr := sdk.AccAddress(nodeAddr(i).Bytes())
		require.NoError(t, testapp.FundAccount(deps.App.BankKeeper, deps.Ctx(), addr, coins))
		_, err := deps.EvmKeeper.ConvertCoinToEvm(deps.GoCtx(), &evm.MsgConvertCoinToEvm{
			Sender: addr.String(), BankCoin: sdk.NewInt64Coin("coin", 500),
			ToEthAddr: eth.EIP55Addr{Address: nodeAddr(i)},
		})
		require.NoError(t, err)
	}
	return cfg
}

func testFlatSnapshots(t *testing.T, cfg treeConfig, numSeeds int64) {
	const numNodes = 12
	deps := evmtest.NewTestDeps()
	cfg = setupTreeState(t, deps, cfg, numNodes)
	storeKeys := deps.App.CommitMultiStore().(*rootmulti.Store).StoreKeysByName()

	var precompileCalls, nestedPrecompileCalls, failedPrecompileCalls, deepest int
	for seed := range numSeeds {
		r := rand.New(rand.NewSource(seed))
		codes := make([][]byte, numNodes)
		for i := range codes {
			codes[i] = randomNode(t, r, cfg, i, numNodes, false)
		}
		tokenCode := randomNode(t, r, cfg, numNodes-6, numNodes, true)

		run := func(flat bool) map[string]any {
			ctx := deps.Ctx()
			ctx = ctx.WithMultiStore(ctx.MultiStore().CacheMultiStore()).
				WithEventManager(sdk.NewEventManager()).
				WithGasMeter(sdk.NewInfiniteGasMeter())
			// Contexts share the last EVM error, and error texts include it. A
			// block starts without one.
			ctx.WithLastErrApplyEvmMsg(nil)
			setup := deps.EvmKeeper.NewSDB(ctx, evmstate.TxConfig{})
			for i, code := range codes {
				setup.SetCode(nodeAddr(i), code)
				setup.AddBalance(nodeAddr(i), uint256.NewInt(100), tracing.BalanceChangeUnspecified)
			}
			setup.CreateContract(cfg.token)
			setup.SetCode(cfg.token, tokenCode)
			setup.Commit()

			deps.EvmKeeper.SetFlatSnapshots(flat)
			defer deps.EvmKeeper.SetFlatSnapshots(false)
			sdb := deps.EvmKeeper.NewSDB(ctx, evmstate.TxConfig{})
			open := 0
			var isPrecompile []bool
			var failures []string
			hooks := &tracing.Hooks{
				OnEnter: func(_ int, _ byte, _, to gethcommon.Address, _ []byte, _ uint64, _ *big.Int) {
					p := to == precompile.PrecompileAddr_FunToken
					isPrecompile = append(isPrecompile, p)
					if p {
						precompileCalls++
						if open > 0 {
							nestedPrecompileCalls++
						}
						open++
						deepest = max(deepest, open)
					}
				},
				OnExit: func(_ int, output []byte, _ uint64, err error, _ bool) {
					last := len(isPrecompile) - 1
					if isPrecompile[last] {
						open--
						if err != nil {
							failedPrecompileCalls++
							failures = append(failures, fmt.Sprintf("%v | %q", err, output))
						}
					}
					isPrecompile = isPrecompile[:last]
				},
			}
			evmObj := deps.EvmKeeper.NewEVM(ctx, evmtest.MOCK_GETH_MESSAGE,
				deps.EvmKeeper.GetEVMConfig(ctx), hooks, sdb)
			root := nodeAddr(0)
			resp, err := deps.EvmKeeper.CallContract(evmObj, deps.Sender.EthAddr, &root,
				nil, 10_000_000, evm.COMMIT_ETH_TX, nil)
			out := map[string]any{
				"a failed precompile calls": failures, // compared first, to explain other differences
				"resp":                      fmt.Sprintf("%+v", resp), "err": fmt.Sprint(err),
				"gas meter": ctx.GasMeter().GasConsumed(),
				"events":    fmt.Sprintf("%+v", ctx.EventManager().Events()),
			}
			for name, key := range storeKeys {
				out["store "+name] = dumpStore(ctx.MultiStore().GetKVStore(key))
			}
			return out
		}

		// Two runs of today's code show that the comparison itself is exact.
		want, control, got := run(false), run(false), run(true)
		names := slices.Sorted(maps.Keys(want))
		for _, name := range names {
			require.Equal(t, want[name], control[name], "control, seed %d: %s", seed, name)
			require.Equal(t, want[name], got[name], "seed %d: %s", seed, name)
		}
	}
	t.Logf("%d trees, %d precompile calls: %d inside another one (depth up to %d), %d failed",
		numSeeds, precompileCalls/3, nestedPrecompileCalls/3, deepest, failedPrecompileCalls/3)
	if cfg.precompiles {
		require.NotZero(t, nestedPrecompileCalls)
		require.NotZero(t, failedPrecompileCalls)
	}
}

func dumpStore(store storetypes.KVStore) (out []string) {
	iter := store.Iterator(nil, nil)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		out = append(out, fmt.Sprintf("%x=%x", iter.Key(), iter.Value()))
	}
	return out
}

// A full block with signed Ethereum transactions gives the same app hash and the
// same transaction results with and without shared snapshot layers.
func TestFlatSnapshotsAppHash(t *testing.T) {
	const numNodes, numTxs = 12, 6
	for seed := range int64(6) {
		db := dbm.NewMemDB()
		deps := evmtest.NewTestDepsWithDB(db)
		cfg := setupTreeState(t, deps, treeConfig{precompiles: true}, numNodes)
		r := rand.New(rand.NewSource(seed))
		sdb := deps.NewStateDB()
		for i := range numNodes {
			sdb.SetCode(nodeAddr(i), randomNode(t, r, cfg, i, numNodes, false))
		}
		sdb.CreateContract(cfg.token)
		sdb.SetCode(cfg.token, randomNode(t, r, cfg, numNodes-6, numNodes, true))
		deps.Commit()
		require.NoError(t, testapp.FundAccount(deps.App.BankKeeper, deps.Ctx(),
			deps.Sender.NibiruAddr, sdk.NewCoins(sdk.NewInt64Coin("unibi", 1_000_000_000))))
		consAddr, err := deps.App.StakingKeeper.GetAllValidators(deps.Ctx())[0].GetConsAddr()
		require.NoError(t, err)

		// The app has no chain ID in tests, which selects the default one.
		signer := gethcore.LatestSignerForChainID(appconst.GetEthChainID(""))
		key, err := deps.Sender.PrivKey.ToECDSA()
		require.NoError(t, err)
		var txs [][]byte
		for nonce := range uint64(numTxs) {
			to := nodeAddr(int(nonce))
			ethTx, err := gethcore.SignTx(gethcore.NewTx(&gethcore.LegacyTx{
				Nonce: nonce, To: &to, Gas: 3_000_000, GasPrice: evm.BASE_FEE_WEI, Value: new(big.Int),
			}), signer, key)
			require.NoError(t, err)
			msg := new(evm.MsgEthereumTx)
			require.NoError(t, msg.FromEthereumTx(ethTx))
			txConfig := deps.App.GetTxConfig()
			tx, err := msg.BuildTx(txConfig.NewTxBuilder(), "unibi")
			require.NoError(t, err)
			bz, err := txConfig.TxEncoder()(tx)
			require.NoError(t, err)
			txs = append(txs, bz)
		}
		block := &abci.RequestFinalizeBlock{
			Txs:  txs,
			Time: deps.Ctx().BlockTime().Add(time.Second), ProposerAddress: consAddr,
		}
		deps.App.Commit()
		block.Height = deps.App.LastBlockHeight() + 1

		run := func(flat bool) *abci.ResponseFinalizeBlock {
			nibiru := app.NewNibiruApp(log.NewNopLogger(), copyDB(t, db), nil, true, sims.EmptyAppOptions{})
			nibiru.EvmKeeper.SetFlatSnapshots(flat)
			resp, err := nibiru.FinalizeBlock(context.Background(), block)
			require.NoError(t, err)
			nibiru.Commit()
			require.Equal(t, resp.AppHash, nibiru.LastCommitID().Hash)
			return resp
		}
		want, got := run(false), run(true)
		require.Equal(t, want.TxResults, got.TxResults, "seed %d", seed)
		require.Equal(t, want.AppHash, got.AppHash, "seed %d", seed)
		for i, result := range want.TxResults {
			require.Zero(t, result.Code, "seed %d, transaction %d: %s", seed, i, result.Log)
		}
	}
}

func copyDB(t *testing.T, from dbm.DB) dbm.DB {
	to := dbm.NewMemDB()
	iter, err := from.Iterator(nil, nil)
	require.NoError(t, err)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		require.NoError(t, to.Set(iter.Key(), iter.Value()))
	}
	return to
}
