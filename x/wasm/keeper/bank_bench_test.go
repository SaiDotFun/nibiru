package keeper

// Bank cost benchmark: the same Sai workloads through x/bank and through a
// bank contract on the Go node, with time, gas, cgo crossings and store
// access per operation. Contract banks: bench-bank, a minimal stand-in, and
// x-bank. The host routes bank operations to the contract the way a
// contract-bank node would: sudo calls for sends, fees and attached funds,
// and raw reads of contract storage for balances.
//
// Build the contracts with the optimizer's toolchain (Rust 1.86 emits no
// bulk memory; wasm-opt rewrites call_indirect for the VM):
//
//	for c in bench-bank x-bank; do
//	  RUSTFLAGS='-C link-arg=-s' CARGO_TARGET_DIR=target/rust-1.86 cargo +1.86.0 \
//	    build --release --lib --target wasm32-unknown-unknown -p $c
//	  bunx --package binaryen@116 wasm-opt -Os \
//	    target/rust-1.86/wasm32-unknown-unknown/release/${c//-/_}.wasm \
//	    -o target/rust-1.86/${c//-/_}.wasm
//	done
//
// then:
//
//	go test ./x/wasm/keeper -run TestBankBench -v
//	go test ./x/wasm/keeper -run '^$' -bench BenchmarkBank -benchtime 2000x
//
// BANK_BENCH_WASM and XBANK_BENCH_WASM point at other builds.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"
	"github.com/stretchr/testify/require"

	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bankkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"

	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// crossings counts calls from Go into the VM and callbacks from the VM into Go.
// Each one crosses cgo.
type crossings struct {
	VMCalls, Gets, Sets, Deletes, Iters, IterNexts, Addrs, Queries, ModuleKV int
}

func (c crossings) callbacks() int {
	return c.Gets + c.Sets + c.Deletes + c.Iters + c.IterNexts + c.Addrs + c.Queries + c.ModuleKV
}

// countingEngine wraps the real VM and counts every cgo crossing.
type countingEngine struct {
	types.WasmEngine
	n *crossings
}

func (e countingEngine) wrap(store wasmvm.KVStore, api wasmvm.GoAPI, q wasmvm.Querier) (wasmvm.KVStore, wasmvm.GoAPI, wasmvm.Querier) {
	e.n.VMCalls++
	human, canon := api.HumanAddress, api.CanonicalAddress
	api.HumanAddress = func(b []byte) (string, uint64, error) { e.n.Addrs++; return human(b) }
	api.CanonicalAddress = func(s string) ([]byte, uint64, error) { e.n.Addrs++; return canon(s) }
	return countingStore{store, e.n}, api, countingQuerier{q, e.n}
}

func (e countingEngine) Instantiate(c wasmvm.Checksum, env wvm.Env, info wvm.MessageInfo, msg []byte, s wasmvm.KVStore, api wasmvm.GoAPI, q wasmvm.Querier, gm wasmvm.GasMeter, limit uint64, cost wvm.UFraction) (*wvm.Response, uint64, error) {
	s, api, q = e.wrap(s, api, q)
	return e.WasmEngine.Instantiate(c, env, info, msg, s, api, q, gm, limit, cost)
}

func (e countingEngine) Execute(c wasmvm.Checksum, env wvm.Env, info wvm.MessageInfo, msg []byte, s wasmvm.KVStore, api wasmvm.GoAPI, q wasmvm.Querier, gm wasmvm.GasMeter, limit uint64, cost wvm.UFraction) (*wvm.Response, uint64, error) {
	s, api, q = e.wrap(s, api, q)
	return e.WasmEngine.Execute(c, env, info, msg, s, api, q, gm, limit, cost)
}

func (e countingEngine) Query(c wasmvm.Checksum, env wvm.Env, msg []byte, s wasmvm.KVStore, api wasmvm.GoAPI, q wasmvm.Querier, gm wasmvm.GasMeter, limit uint64, cost wvm.UFraction) ([]byte, uint64, error) {
	s, api, q = e.wrap(s, api, q)
	return e.WasmEngine.Query(c, env, msg, s, api, q, gm, limit, cost)
}

func (e countingEngine) Sudo(c wasmvm.Checksum, env wvm.Env, msg []byte, s wasmvm.KVStore, api wasmvm.GoAPI, q wasmvm.Querier, gm wasmvm.GasMeter, limit uint64, cost wvm.UFraction) (*wvm.Response, uint64, error) {
	s, api, q = e.wrap(s, api, q)
	return e.WasmEngine.Sudo(c, env, msg, s, api, q, gm, limit, cost)
}

func (e countingEngine) Reply(c wasmvm.Checksum, env wvm.Env, reply wvm.Reply, s wasmvm.KVStore, api wasmvm.GoAPI, q wasmvm.Querier, gm wasmvm.GasMeter, limit uint64, cost wvm.UFraction) (*wvm.Response, uint64, error) {
	s, api, q = e.wrap(s, api, q)
	return e.WasmEngine.Reply(c, env, reply, s, api, q, gm, limit, cost)
}

type countingStore struct {
	wasmvm.KVStore
	n *crossings
}

func (s countingStore) Get(key []byte) []byte { s.n.Gets++; return s.KVStore.Get(key) }
func (s countingStore) Set(key, value []byte) { s.n.Sets++; s.KVStore.Set(key, value) }
func (s countingStore) Delete(key []byte)     { s.n.Deletes++; s.KVStore.Delete(key) }

func (s countingStore) Iterator(start, end []byte) wvm.Iterator {
	s.n.Iters++
	return countingIterator{s.KVStore.Iterator(start, end), s.n}
}

func (s countingStore) ReverseIterator(start, end []byte) wvm.Iterator {
	s.n.Iters++
	return countingIterator{s.KVStore.ReverseIterator(start, end), s.n}
}

type countingIterator struct {
	wvm.Iterator
	n *crossings
}

func (it countingIterator) Next() { it.n.IterNexts++; it.Iterator.Next() }

// countingQuerier keeps the module KV read extension the VM looks for.
type countingQuerier struct {
	wasmvm.Querier
	n *crossings
}

func (q countingQuerier) Query(req wvm.QueryRequest, limit uint64) ([]byte, error) {
	q.n.Queries++
	return q.Querier.Query(req, limit)
}

func (q countingQuerier) ModuleKVRead(req []byte, limit uint64) ([]byte, error) {
	q.n.ModuleKV++
	reader, ok := q.Querier.(interface {
		ModuleKVRead([]byte, uint64) ([]byte, error)
	})
	if !ok {
		return nil, fmt.Errorf("module KV reads disabled")
	}
	return reader.ModuleKVRead(req, limit)
}

// storeOps counts accesses that reach the committed store, read from the
// multistore tracer. Reads served by a transaction's cache are not counted.
type storeOps struct{ Reads, Writes, Deletes, IterSteps int }

func (o *storeOps) Write(p []byte) (int, error) {
	for _, line := range bytes.Split(bytes.TrimSpace(p), []byte("\n")) {
		if len(line) == 0 {
			continue // the tracer writes each newline on its own
		}
		var op struct{ Operation string }
		if err := json.Unmarshal(line, &op); err != nil {
			return 0, err
		}
		switch op.Operation {
		case "read":
			o.Reads++
		case "write":
			o.Writes++
		case "delete":
			o.Deletes++
		case "iterKey":
			o.IterSteps++
		}
	}
	return len(p), nil
}

const (
	benchFeeDenom   = "unibi"
	benchQuoteDenom = "uusdc"
)

// contractBank describes one bank contract to the harness. Both contracts
// take the same sudo and query messages; only instantiation and the storage
// layout differ.
type contractBank struct {
	name   string
	envVar string
	file   string // under target/rust-1.86
	init   func(gov string, balances []map[string]any) any
	// rawKey and rawAmount read a balance straight from contract storage.
	rawKey    func(addr sdk.AccAddress, denom string) []byte
	rawAmount func(value []byte) (sdkmath.Int, error)
	// weiKey is the record of NIBI below one unibi; nil when the contract
	// keeps none.
	weiKey func(addr sdk.AccAddress) []byte
}

var (
	standInBank = contractBank{
		name: "stand_in", envVar: "BANK_BENCH_WASM", file: "bench_bank.wasm",
		init: func(_ string, balances []map[string]any) any {
			return map[string]any{"genesis": map[string]any{"balances": balances}}
		},
		// balance_key in wasm-contracts/bench-bank.
		rawKey: func(addr sdk.AccAddress, denom string) []byte {
			return append(append(append([]byte("b"), addr.String()...), 0), denom...)
		},
		rawAmount: func(value []byte) (sdkmath.Int, error) {
			if len(value) != 16 {
				return sdkmath.Int{}, fmt.Errorf("balance record of %d bytes", len(value))
			}
			return sdkmath.NewIntFromBigInt(new(big.Int).SetBytes(value)), nil
		},
	}
	xBank = contractBank{
		name: "x_bank", envVar: "XBANK_BENCH_WASM", file: "x_bank.wasm",
		init: func(gov string, balances []map[string]any) any {
			return map[string]any{
				"policy": map[string]any{
					"authority": gov, "default_send_enabled": true,
					"send_enabled": map[string]bool{}, "blocked": []string{},
				},
				"minters": []any{},
				"genesis": map[string]any{
					"balances": balances, "supply": []any{}, "metadata": []any{}, "wei": []any{},
				},
			}
		},
		// The Go bank store's key, which x-bank keeps (wasm-contracts/x-bank/src/state.rs).
		rawKey: func(addr sdk.AccAddress, denom string) []byte {
			return append(append([]byte{0x02, byte(len(addr))}, addr...), denom...)
		},
		rawAmount: func(value []byte) (sdkmath.Int, error) {
			amount, ok := sdkmath.NewIntFromString(string(value))
			if !ok {
				return sdkmath.Int{}, fmt.Errorf("balance record %q", value)
			}
			return amount, nil
		},
		weiKey: func(addr sdk.AccAddress) []byte {
			return append(append([]byte{0x0f}, addr.String()...), 0)
		},
	}
)

func (cb contractBank) wasm(tb testing.TB) []byte {
	tb.Helper()
	path := os.Getenv(cb.envVar)
	if path == "" {
		path = filepath.Join("..", "..", "..", "target", "rust-1.86", cb.file)
	}
	code, err := os.ReadFile(path)
	if err != nil {
		tb.Skipf("%s not built (%v); see the build commands at the top of this file", cb.name, err)
	}
	return code
}

// bankBench is one chain with x/bank and one bank contract holding the same
// balances, plus a perp stand-in and a vault settling through each bank.
type bankBench struct {
	ctx     sdk.Context
	keepers TestKeepers
	n       *crossings
	cb      contractBank
	// routed sends contract bank calls and balance queries to the contract.
	routed bool

	trader, other, feeCollector sdk.AccAddress

	bank                        sdk.AccAddress
	perpNative, vaultNative     sdk.AccAddress
	perpContract, vaultContract sdk.AccAddress
}

func newBankBench(tb testing.TB, cb contractBank) *bankBench {
	tb.Helper()
	bankCode, standInCode := cb.wasm(tb), standInBank.wasm(tb)
	b := &bankBench{n: &crossings{}, cb: cb}
	ctx, keepers := CreateTestInput(tb, false, AvailableCapabilities,
		WithWasmEngineDecorator(func(old types.WasmEngine) types.WasmEngine {
			return countingEngine{old, b.n}
		}),
		WithMessageHandlerDecorator(func(old Messenger) Messenger { return routingMessenger{old, b} }),
		WithQueryHandlerDecorator(func(old WasmVMQueryHandler) WasmVMQueryHandler { return routingQuerier{old, b} }),
	)
	b.ctx, b.keepers = ctx, keepers
	b.trader, b.other = DeterministicAccountAddress(tb, 1), DeterministicAccountAddress(tb, 2)
	b.feeCollector = authtypes.NewModuleAddress(authtypes.FeeCollectorName)

	deployer := DeterministicAccountAddress(tb, 3)
	store := func(code []byte) uint64 {
		codeID, _, err := keepers.ContractKeeper.Create(ctx, deployer, code, nil)
		require.NoError(tb, err)
		require.NoError(tb, keepers.ContractKeeper.PinCode(ctx, codeID))
		return codeID
	}
	instantiate := func(codeID uint64, init any) sdk.AccAddress {
		msg, err := json.Marshal(init)
		require.NoError(tb, err)
		addr, _, err := keepers.ContractKeeper.Instantiate(ctx, codeID, deployer, deployer, msg, "bench", nil)
		require.NoError(tb, err)
		return addr
	}

	// The same starting balances in both banks.
	start := sdk.NewCoins(sdk.NewInt64Coin(benchFeeDenom, 1e15), sdk.NewInt64Coin(benchQuoteDenom, 1e15))
	var genesis []map[string]any
	for _, addr := range []sdk.AccAddress{b.trader, b.other} {
		fundAccounts(tb, ctx, keepers.AccountKeeper, keepers.BankKeeper, addr, start)
		genesis = append(genesis, map[string]any{"address": addr.String(), "coins": start})
	}
	gov := authtypes.NewModuleAddress("gov").String()
	b.bank = instantiate(store(bankCode), cb.init(gov, genesis))
	standIn := store(standInCode)
	empty := standInBank.init(gov, []map[string]any{})
	b.perpNative, b.vaultNative = instantiate(standIn, empty), instantiate(standIn, empty)
	b.perpContract, b.vaultContract = instantiate(standIn, empty), instantiate(standIn, empty)
	if cb.weiKey != nil { // half a unibi of wei, so the EVM read finds a record
		_, err := keepers.WasmKeeper.Sudo(ctx, b.bank, bankMsg("change_wei", map[string]any{
			"changes": []any{map[string]any{"add": map[string]any{"address": b.trader.String(), "wei": "500000000000"}}},
		}))
		require.NoError(tb, err)
	}
	return b
}

// Bank contract messages, shared by both contracts.
func bankMsg(kind string, fields map[string]any) []byte {
	bz, err := json.Marshal(map[string]any{kind: fields})
	if err != nil {
		panic(err)
	}
	return bz
}

func (b *bankBench) sudo(ctx sdk.Context, kind string, fields map[string]any) error {
	_, err := b.keepers.WasmKeeper.Sudo(ctx, b.bank, bankMsg(kind, fields))
	return err
}

func queryBalance(addr sdk.AccAddress, denom string) []byte {
	return bankMsg("balance", map[string]any{"address": addr.String(), "denom": denom})
}

func (b *bankBench) rawBalance(ctx sdk.Context, addr sdk.AccAddress, denom string) (sdk.Coin, error) {
	value := b.keepers.WasmKeeper.QueryRaw(ctx, b.bank, b.cb.rawKey(addr, denom))
	if value == nil {
		return sdk.NewInt64Coin(denom, 0), nil
	}
	amount, err := b.cb.rawAmount(value)
	return sdk.NewCoin(denom, amount), err
}

// routingMessenger hands a contract's bank sends and attached funds to the
// bank contract while b.routed is set, as a contract-bank host would.
type routingMessenger struct {
	Messenger
	b *bankBench
}

func (m routingMessenger) DispatchMsg(ctx sdk.Context, contract sdk.AccAddress, port string, msg wvm.CosmosMsg) ([]sdk.Event, [][]byte, error) {
	if m.b.routed {
		switch {
		case msg.Bank != nil && msg.Bank.Send != nil:
			err := m.b.sudo(ctx, "send", map[string]any{
				"from": contract.String(), "to": msg.Bank.Send.ToAddress, "amount": msg.Bank.Send.Amount,
			})
			return nil, nil, err
		case msg.Wasm != nil && msg.Wasm.Execute != nil && len(msg.Wasm.Execute.Funds) > 0:
			exec := *msg.Wasm.Execute
			if err := m.b.sudo(ctx, "attach_funds", map[string]any{
				"from": contract.String(), "contract": exec.ContractAddr, "amount": exec.Funds,
			}); err != nil {
				return nil, nil, err
			}
			exec.Funds = nil
			msg.Wasm = &wvm.WasmMsg{Execute: &exec}
		}
	}
	return m.Messenger.DispatchMsg(ctx, contract, port, msg)
}

// routingQuerier answers a contract's bank balance query from the bank
// contract's storage while b.routed is set.
type routingQuerier struct {
	WasmVMQueryHandler
	b *bankBench
}

func (q routingQuerier) HandleQuery(ctx sdk.Context, caller sdk.AccAddress, req wvm.QueryRequest) ([]byte, error) {
	if q.b.routed && req.Bank != nil && req.Bank.Balance != nil {
		addr, err := sdk.AccAddressFromBech32(req.Bank.Balance.Address)
		if err != nil {
			return nil, err
		}
		coin, err := q.b.rawBalance(ctx, addr, req.Bank.Balance.Denom)
		if err != nil {
			return nil, err
		}
		return json.Marshal(wvm.BalanceResponse{Amount: wvm.Coin{Denom: coin.Denom, Amount: coin.Amount.String()}})
	}
	return q.WasmVMQueryHandler.HandleQuery(ctx, caller, req)
}

var (
	benchFee     = sdk.NewCoins(sdk.NewInt64Coin(benchFeeDenom, 2_500))
	benchAmount  = sdk.NewCoins(sdk.NewInt64Coin(benchQuoteDenom, 1_000_000))
	benchPayout  = sdk.NewInt64Coin(benchQuoteDenom, 900_000)
	benchSettle  = sdk.NewInt64Coin(benchQuoteDenom, 100_000)
	benchTradeIn = sdk.NewCoins(benchPayout.Add(benchSettle))
)

func tradeMsg(trader, vault sdk.AccAddress) []byte {
	bz, err := json.Marshal(map[string]any{"trade": map[string]any{
		"payout_to": trader.String(), "payout": benchPayout,
		"vault": vault.String(), "settle": benchSettle,
	}})
	if err != nil {
		panic(err)
	}
	return bz
}

// workload is one operation done through each bank. Contract-only variants
// leave native nil.
type workload struct {
	name             string
	native, contract func(b *bankBench, ctx sdk.Context) error
	needsWei         bool // contract side runs only on a bank with wei records
}

func bankWorkloads() []workload {
	noop := []byte(`{"noop":{}}`)
	return []workload{
		{
			// A user's MsgSend; the contract-bank host turns it into sudo send.
			name: "transfer_msg",
			native: func(b *bankBench, ctx sdk.Context) error {
				_, err := bankkeeper.NewMsgServerImpl(b.keepers.BankKeeper).Send(ctx,
					banktypes.NewMsgSend(b.trader, b.other, benchAmount))
				return err
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				return b.sudo(ctx, "send", map[string]any{"from": b.trader.String(), "to": b.other.String(), "amount": benchAmount})
			},
		},
		{
			// A Go keeper or the EVM moving coins without send restrictions.
			name: "transfer_host",
			native: func(b *bankBench, ctx sdk.Context) error {
				return b.keepers.BankKeeper.SendCoins(ctx, b.trader, b.other, benchAmount)
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				return b.sudo(ctx, "transfer", map[string]any{"from": b.trader.String(), "to": b.other.String(), "amount": benchAmount})
			},
		},
		{
			// The ante handler's fee deduction into the fee collector.
			name: "fee_deduction",
			native: func(b *bankBench, ctx sdk.Context) error {
				return b.keepers.BankKeeper.SendCoinsFromAccountToModule(ctx, b.trader, authtypes.FeeCollectorName, benchFee)
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				return b.sudo(ctx, "pay_fee", map[string]any{"payer": b.trader.String(), "amount": benchFee})
			},
		},
		{
			// MsgExecuteContract with attached funds to a contract that does
			// nothing. The contract-bank host moves the funds with a sudo call
			// first.
			name: "attached_funds",
			native: func(b *bankBench, ctx sdk.Context) error {
				_, err := b.keepers.ContractKeeper.Execute(ctx, b.vaultNative, b.trader, noop, benchAmount)
				return err
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				if err := b.sudo(ctx, "attach_funds", map[string]any{
					"from": b.trader.String(), "contract": b.vaultContract.String(), "amount": benchAmount,
				}); err != nil {
					return err
				}
				_, err := b.keepers.ContractKeeper.Execute(ctx, b.vaultContract, b.trader, noop, nil)
				return err
			},
		},
		{
			// A Go keeper reading a balance: GetBalance, or a raw read of the
			// contract's record.
			name: "balance_host",
			native: func(b *bankBench, ctx sdk.Context) error {
				b.keepers.BankKeeper.GetBalance(ctx, b.trader, benchQuoteDenom)
				return nil
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				_, err := b.rawBalance(ctx, b.trader, benchQuoteDenom)
				return err
			},
		},
		{
			// The EVM's 18-decimal NIBI balance: the unibi record and the wei
			// record (decision D19). Compare with balance_host, one read.
			name:     "evm_balance",
			needsWei: true,
			contract: func(b *bankBench, ctx sdk.Context) error {
				if _, err := b.rawBalance(ctx, b.trader, benchFeeDenom); err != nil {
					return err
				}
				if b.keepers.WasmKeeper.QueryRaw(ctx, b.bank, b.cb.weiKey(b.trader)) == nil {
					return fmt.Errorf("missing wei record")
				}
				return nil
			},
		},
		{
			// The same read through the contract's smart query.
			name: "balance_host_smart",
			contract: func(b *bankBench, ctx sdk.Context) error {
				_, err := b.keepers.WasmKeeper.QuerySmart(ctx, b.bank, queryBalance(b.trader, benchQuoteDenom))
				return err
			},
		},
		{
			// The bank calls of one Sai trade round trip: fee deduction,
			// collateral attached to the perp, the perp reading its balance,
			// a payout to the trader, and a funded fee settlement to a vault.
			name: "sai_trade",
			native: func(b *bankBench, ctx sdk.Context) error {
				if err := b.keepers.BankKeeper.SendCoinsFromAccountToModule(ctx, b.trader, authtypes.FeeCollectorName, benchFee); err != nil {
					return err
				}
				_, err := b.keepers.ContractKeeper.Execute(ctx, b.perpNative, b.trader, tradeMsg(b.trader, b.vaultNative), benchTradeIn)
				return err
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				if err := b.sudo(ctx, "pay_fee", map[string]any{"payer": b.trader.String(), "amount": benchFee}); err != nil {
					return err
				}
				if err := b.sudo(ctx, "attach_funds", map[string]any{
					"from": b.trader.String(), "contract": b.perpContract.String(), "amount": benchTradeIn,
				}); err != nil {
					return err
				}
				_, err := b.keepers.ContractKeeper.Execute(ctx, b.perpContract, b.trader, tradeMsg(b.trader, b.vaultContract), nil)
				return err
			},
		},
	}
}

// opCost is what one operation costs, measured outside the timed loop.
type opCost struct {
	Gas   uint64
	Cross crossings
	Store storeOps
}

// runTx runs op as one transaction: a cached context, written on success.
func (b *bankBench) runTx(op func(*bankBench, sdk.Context) error, routed bool) (uint64, error) {
	b.routed = routed
	defer func() { b.routed = false }()
	gm := sdk.NewInfiniteGasMeter()
	ctx, write := b.ctx.WithGasMeter(gm).CacheContext()
	if err := op(b, ctx); err != nil {
		return 0, err
	}
	write()
	return gm.GasConsumed(), nil
}

// measure runs op once with the crossing counters and store tracer on.
func (b *bankBench) measure(op func(*bankBench, sdk.Context) error, routed bool) (opCost, error) {
	var ops storeOps
	b.keepers.MultiStore.SetTracer(&ops)
	defer b.keepers.MultiStore.SetTracer(nil)
	*b.n = crossings{}
	gas, err := b.runTx(op, routed)
	return opCost{Gas: gas, Cross: *b.n, Store: ops}, err
}

type benchSide struct {
	name   string
	op     func(*bankBench, sdk.Context) error
	routed bool
}

func (w workload) sides(cb contractBank) []benchSide {
	var out []benchSide
	if w.native != nil {
		out = append(out, benchSide{"xbank", w.native, false})
	}
	if w.contract != nil && (!w.needsWei || cb.weiKey != nil) {
		out = append(out, benchSide{cb.name, w.contract, true})
	}
	return out
}

// TestBankBench runs every workload once through x/bank and each built bank
// contract, checks that every account ends with the same balances in both,
// and logs the cost table.
func TestBankBench(t *testing.T) {
	if info, err := wasmvm.LibwasmvmBuildInfo(); err == nil {
		t.Logf("libwasmvm %s compiler=%s %s", info.Version, info.Compiler, info.CompilerVersion)
	}
	for _, cb := range []contractBank{standInBank, xBank} {
		t.Run(cb.name, func(t *testing.T) {
			b := newBankBench(t, cb)
			for _, w := range bankWorkloads() {
				for _, side := range w.sides(cb) {
					c, err := b.measure(side.op, side.routed)
					require.NoError(t, err, "%s %s", w.name, side.name)
					t.Logf("%-18s %-8s gas=%-6d vm=%d cb=%-2d %+v store=%+v",
						w.name, side.name, c.Gas, c.Cross.VMCalls, c.Cross.callbacks(), c.Cross, c.Store)
				}
			}
			pairs := [][2]sdk.AccAddress{
				{b.trader, b.trader}, {b.other, b.other}, {b.feeCollector, b.feeCollector},
				{b.perpNative, b.perpContract}, {b.vaultNative, b.vaultContract},
			}
			for _, pair := range pairs {
				for _, denom := range []string{benchFeeDenom, benchQuoteDenom} {
					want := b.keepers.BankKeeper.GetBalance(b.ctx, pair[0], denom)
					got, err := b.rawBalance(b.ctx, pair[1], denom)
					require.NoError(t, err)
					require.Equal(t, want.String(), got.String(), "balance of %s", pair[1])
					smart, err := b.keepers.WasmKeeper.QuerySmart(b.ctx, b.bank, queryBalance(pair[1], denom))
					require.NoError(t, err)
					var coin sdk.Coin
					require.NoError(t, json.Unmarshal(smart, &coin))
					require.Equal(t, want.String(), coin.String(), "smart balance of %s", pair[1])
				}
			}
		})
	}
}

// BenchmarkBank times each workload through x/bank and each built bank
// contract with pinned code and warm caches, and reports gas, crossings and
// store access per operation.
func BenchmarkBank(bm *testing.B) {
	info, err := wasmvm.LibwasmvmBuildInfo()
	require.NoError(bm, err)
	if info.Compiler != "cranelift" {
		bm.Fatalf("libwasmvm compiler is %q; build it with cranelift", info.Compiler)
	}
	for _, cb := range []contractBank{standInBank, xBank} {
		bm.Run(cb.name, func(bm *testing.B) {
			b := newBankBench(bm, cb)
			for _, w := range bankWorkloads() {
				for _, side := range w.sides(cb) {
					bm.Run(w.name+"/"+side.name, func(bm *testing.B) {
						c, err := b.measure(side.op, side.routed)
						require.NoError(bm, err)
						for range 3 { // warm the module and store caches
							_, err := b.runTx(side.op, side.routed)
							require.NoError(bm, err)
						}
						bm.ResetTimer()
						for range bm.N {
							if _, err := b.runTx(side.op, side.routed); err != nil {
								bm.Fatal(err)
							}
						}
						bm.StopTimer()
						bm.ReportMetric(float64(c.Gas), "gas/op")
						bm.ReportMetric(float64(c.Cross.VMCalls), "vmcalls/op")
						bm.ReportMetric(float64(c.Cross.callbacks()), "callbacks/op")
						bm.ReportMetric(float64(c.Store.Reads), "reads/op")
						bm.ReportMetric(float64(c.Store.Writes+c.Store.Deletes), "writes/op")
					})
				}
			}
		})
	}
}
