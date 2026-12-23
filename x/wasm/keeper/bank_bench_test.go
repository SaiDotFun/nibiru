package keeper

// Bank cost benchmark: the same Sai workloads through x/bank and through a
// bank contract on the Go node, with time, gas, cgo crossings and store
// access per operation.
//
// Build the contract first. Rust 1.87+ emits bulk memory, which the VM
// refuses, so target the MVP:
//
//	RUSTFLAGS='-C link-arg=-s -C target-cpu=mvp' cargo build --release --lib \
//	  --target wasm32-unknown-unknown -p bench-bank
//
// then:
//
//	go test ./x/wasm/keeper -run TestBankBench -v
//	go test ./x/wasm/keeper -run '^$' -bench BenchmarkBank -benchtime 2000x
//
// BANK_BENCH_WASM points at another build of the contract.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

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

// bankBench holds one chain with both banks: x/bank and a bank contract with
// the same balances, plus a perp stand-in and a vault for each.
type bankBench struct {
	ctx     sdk.Context
	keepers TestKeepers
	n       *crossings

	trader, other sdk.AccAddress
	feeCollector  sdk.AccAddress

	bank                        sdk.AccAddress // bank contract
	perpNative, vaultNative     sdk.AccAddress // settle through x/bank
	perpContract, vaultContract sdk.AccAddress // settle through the bank contract
}

func benchBankWasm(tb testing.TB) []byte {
	tb.Helper()
	path := os.Getenv("BANK_BENCH_WASM")
	if path == "" {
		path = filepath.Join("..", "..", "..", "target", "wasm32-unknown-unknown", "release", "bench_bank.wasm")
	}
	code, err := os.ReadFile(path)
	if err != nil {
		tb.Skipf("bank contract not built (%v); see the build command at the top of this file", err)
	}
	return code
}

func newBankBench(tb testing.TB) *bankBench {
	tb.Helper()
	code := benchBankWasm(tb)
	n := &crossings{}
	decorate := WithWasmEngineDecorator(func(old types.WasmEngine) types.WasmEngine {
		return countingEngine{old, n}
	})
	ctx, keepers := CreateTestInput(tb, false, AvailableCapabilities, decorate)
	b := &bankBench{
		ctx: ctx, keepers: keepers, n: n,
		trader:       DeterministicAccountAddress(tb, 1),
		other:        DeterministicAccountAddress(tb, 2),
		feeCollector: authtypes.NewModuleAddress(authtypes.FeeCollectorName),
	}
	deployer := DeterministicAccountAddress(tb, 3)
	codeID, _, err := keepers.ContractKeeper.Create(ctx, deployer, code, nil)
	require.NoError(tb, err)
	require.NoError(tb, keepers.ContractKeeper.PinCode(ctx, codeID))
	instantiate := func(init string) sdk.AccAddress {
		addr, _, err := keepers.ContractKeeper.Instantiate(ctx, codeID, deployer, deployer, []byte(init), "bench", nil)
		require.NoError(tb, err)
		return addr
	}
	b.bank = instantiate(`{}`)
	b.perpNative, b.vaultNative = instantiate(`{}`), instantiate(`{}`)
	b.perpContract = instantiate(fmt.Sprintf(`{"bank":%q}`, b.bank.String()))
	b.vaultContract = instantiate(`{}`)

	// The same starting balances in both banks.
	start := sdk.NewCoins(sdk.NewInt64Coin(benchFeeDenom, 1e15), sdk.NewInt64Coin(benchQuoteDenom, 1e15))
	for _, addr := range []sdk.AccAddress{b.trader, b.other} {
		fundAccounts(tb, ctx, keepers.AccountKeeper, keepers.BankKeeper, addr, start)
		_, err := keepers.WasmKeeper.Sudo(ctx, b.bank, sudoMint(addr, start))
		require.NoError(tb, err)
	}
	return b
}

// Bank contract messages. Swapping in another bank contract means changing
// only these four functions.
func coinsJSON(coins sdk.Coins) string {
	bz, err := json.Marshal(coins)
	if err != nil {
		panic(err)
	}
	return string(bz)
}

func sudoMint(to sdk.AccAddress, coins sdk.Coins) []byte {
	return []byte(fmt.Sprintf(`{"mint":{"to_address":%q,"amount":%s}}`, to.String(), coinsJSON(coins)))
}

func sudoSend(from, to sdk.AccAddress, coins sdk.Coins) []byte {
	return []byte(fmt.Sprintf(`{"send":{"from_address":%q,"to_address":%q,"amount":%s}}`, from.String(), to.String(), coinsJSON(coins)))
}

func executeSend(to sdk.AccAddress, coins sdk.Coins) []byte {
	return []byte(fmt.Sprintf(`{"send":{"to_address":%q,"amount":%s}}`, to.String(), coinsJSON(coins)))
}

func queryBalance(addr sdk.AccAddress, denom string) []byte {
	return []byte(fmt.Sprintf(`{"balance":{"address":%q,"denom":%q}}`, addr.String(), denom))
}

// rawBalanceKey matches balance_key in wasm-contracts/bench-bank.
func rawBalanceKey(addr sdk.AccAddress, denom string) []byte {
	return append(append(append([]byte("b"), addr.String()...), 0), denom...)
}

var (
	benchFee     = sdk.NewCoins(sdk.NewInt64Coin(benchFeeDenom, 2_500))
	benchAmount  = sdk.NewCoins(sdk.NewInt64Coin(benchQuoteDenom, 1_000_000))
	benchPayout  = sdk.NewInt64Coin(benchQuoteDenom, 900_000)
	benchSettle  = sdk.NewInt64Coin(benchQuoteDenom, 100_000)
	benchTradeIn = sdk.NewCoins(benchPayout.Add(benchSettle))
)

func tradeMsg(trader, vault sdk.AccAddress) []byte {
	payout, _ := json.Marshal(benchPayout)
	settle, _ := json.Marshal(benchSettle)
	return []byte(fmt.Sprintf(`{"trade":{"payout_to":%q,"payout":%s,"vault":%q,"settle":%s}}`,
		trader.String(), payout, vault.String(), settle))
}

// workload is one operation done through each bank. Contract-only variants
// leave native nil.
type workload struct {
	name             string
	native, contract func(b *bankBench, ctx sdk.Context) error
}

func bankWorkloads() []workload {
	noop := []byte(`{"noop":{}}`)
	return []workload{
		{
			// A user's MsgSend; through the contract, a MsgExecuteContract.
			name: "transfer_msg",
			native: func(b *bankBench, ctx sdk.Context) error {
				_, err := bankkeeper.NewMsgServerImpl(b.keepers.BankKeeper).Send(ctx,
					banktypes.NewMsgSend(b.trader, b.other, benchAmount))
				return err
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				_, err := b.keepers.ContractKeeper.Execute(ctx, b.bank, b.trader, executeSend(b.other, benchAmount), nil)
				return err
			},
		},
		{
			// A Go keeper or the EVM moving coins: SendCoins, or a sudo call.
			name: "transfer_host",
			native: func(b *bankBench, ctx sdk.Context) error {
				return b.keepers.BankKeeper.SendCoins(ctx, b.trader, b.other, benchAmount)
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				_, err := b.keepers.WasmKeeper.Sudo(ctx, b.bank, sudoSend(b.trader, b.other, benchAmount))
				return err
			},
		},
		{
			// The ante handler's fee deduction into the fee collector.
			name: "fee_deduction",
			native: func(b *bankBench, ctx sdk.Context) error {
				return b.keepers.BankKeeper.SendCoinsFromAccountToModule(ctx, b.trader, authtypes.FeeCollectorName, benchFee)
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				_, err := b.keepers.WasmKeeper.Sudo(ctx, b.bank, sudoSend(b.trader, b.feeCollector, benchFee))
				return err
			},
		},
		{
			// MsgExecuteContract with attached funds to a contract that does
			// nothing. Through the contract bank the host moves the funds with
			// a sudo call first.
			name: "attached_funds",
			native: func(b *bankBench, ctx sdk.Context) error {
				_, err := b.keepers.ContractKeeper.Execute(ctx, b.vaultNative, b.trader, noop, benchAmount)
				return err
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				if _, err := b.keepers.WasmKeeper.Sudo(ctx, b.bank, sudoSend(b.trader, b.vaultContract, benchAmount)); err != nil {
					return err
				}
				_, err := b.keepers.ContractKeeper.Execute(ctx, b.vaultContract, b.trader, noop, nil)
				return err
			},
		},
		{
			// A Go keeper reading a balance: GetBalance, or a smart query.
			name: "balance_host",
			native: func(b *bankBench, ctx sdk.Context) error {
				b.keepers.BankKeeper.GetBalance(ctx, b.trader, benchQuoteDenom)
				return nil
			},
			contract: func(b *bankBench, ctx sdk.Context) error {
				_, err := b.keepers.WasmKeeper.QuerySmart(ctx, b.bank, queryBalance(b.trader, benchQuoteDenom))
				return err
			},
		},
		{
			// The same read with the host decoding contract storage directly.
			name: "balance_host_raw",
			contract: func(b *bankBench, ctx sdk.Context) error {
				if b.keepers.WasmKeeper.QueryRaw(ctx, b.bank, rawBalanceKey(b.trader, benchQuoteDenom)) == nil {
					return fmt.Errorf("missing balance record")
				}
				return nil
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
				if _, err := b.keepers.WasmKeeper.Sudo(ctx, b.bank, sudoSend(b.trader, b.feeCollector, benchFee)); err != nil {
					return err
				}
				if _, err := b.keepers.WasmKeeper.Sudo(ctx, b.bank, sudoSend(b.trader, b.perpContract, benchTradeIn)); err != nil {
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
func (b *bankBench) runTx(op func(*bankBench, sdk.Context) error) error {
	ctx, write := b.ctx.WithGasMeter(sdk.NewInfiniteGasMeter()).CacheContext()
	if err := op(b, ctx); err != nil {
		return err
	}
	write()
	return nil
}

// measure runs op once with counters and the store tracer on.
func (b *bankBench) measure(op func(*bankBench, sdk.Context) error) (opCost, error) {
	var ops storeOps
	b.keepers.MultiStore.SetTracer(&ops)
	defer b.keepers.MultiStore.SetTracer(nil)
	*b.n = crossings{}
	gm := sdk.NewInfiniteGasMeter()
	ctx, write := b.ctx.WithGasMeter(gm).CacheContext()
	if err := op(b, ctx); err != nil {
		return opCost{}, err
	}
	write()
	return opCost{Gas: gm.GasConsumed(), Cross: *b.n, Store: ops}, nil
}

func balances(tb testing.TB, b *bankBench, addr sdk.AccAddress) (native, contract sdk.Coins) {
	for _, denom := range []string{benchFeeDenom, benchQuoteDenom} {
		native = native.Add(b.keepers.BankKeeper.GetBalance(b.ctx, addr, denom))
		contract = contract.Add(mustContractBalance(tb, b, addr, denom))
	}
	return native, contract
}

// TestBankBench runs every workload once through both banks, checks that the
// trader ends with the same balances in each, and logs the cost table.
func TestBankBench(t *testing.T) {
	b := newBankBench(t)
	if info, err := wasmvm.LibwasmvmBuildInfo(); err == nil {
		t.Logf("libwasmvm %s compiler=%s %s", info.Version, info.Compiler, info.CompilerVersion)
	}
	for _, w := range bankWorkloads() {
		for _, side := range []struct {
			name string
			op   func(*bankBench, sdk.Context) error
		}{{"x/bank", w.native}, {"contract", w.contract}} {
			if side.op == nil {
				continue
			}
			c, err := b.measure(side.op)
			require.NoError(t, err, "%s %s", w.name, side.name)
			t.Logf("%-16s %-8s gas=%-7d vm_calls=%d callbacks=%-3d %+v store=%+v",
				w.name, side.name, c.Gas, c.Cross.VMCalls, c.Cross.callbacks(), c.Cross, c.Store)
		}
	}
	native, contract := balances(t, b, b.trader)
	require.Equal(t, native.String(), contract.String(), "trader balances differ between banks")
	for _, pair := range [][2]sdk.AccAddress{{b.other, b.other}, {b.vaultNative, b.vaultContract}} {
		n, _ := balances(t, b, pair[0])
		_, c := balances(t, b, pair[1])
		require.Equal(t, n.String(), c.String())
	}
	// The perps keep nothing after a round trip.
	require.True(t, b.keepers.BankKeeper.GetAllBalances(b.ctx, b.perpNative).IsZero())
	_, perp := balances(t, b, b.perpContract)
	require.True(t, perp.IsZero(), perp.String())
	require.Equal(t,
		b.keepers.BankKeeper.GetBalance(b.ctx, b.feeCollector, benchFeeDenom).String(),
		mustContractBalance(t, b, b.feeCollector, benchFeeDenom).String())
}

func mustContractBalance(tb testing.TB, b *bankBench, addr sdk.AccAddress, denom string) sdk.Coin {
	tb.Helper()
	resp, err := b.keepers.WasmKeeper.QuerySmart(b.ctx, b.bank, queryBalance(addr, denom))
	require.NoError(tb, err)
	var out struct{ Amount sdk.Coin }
	require.NoError(tb, json.Unmarshal(resp, &out))
	return out.Amount
}

// BenchmarkBank times each workload through both banks with pinned code and
// warm caches, and reports gas, crossings and store access per operation.
func BenchmarkBank(bm *testing.B) {
	b := newBankBench(bm)
	info, err := wasmvm.LibwasmvmBuildInfo()
	require.NoError(bm, err)
	if info.Compiler != "cranelift" {
		bm.Fatalf("libwasmvm compiler is %q; build it with cranelift", info.Compiler)
	}
	for _, w := range bankWorkloads() {
		for _, side := range []struct {
			name string
			op   func(*bankBench, sdk.Context) error
		}{{"xbank", w.native}, {"contract", w.contract}} {
			if side.op == nil {
				continue
			}
			bm.Run(w.name+"/"+side.name, func(bm *testing.B) {
				c, err := b.measure(side.op)
				require.NoError(bm, err)
				for range 3 { // warm the module and store caches
					require.NoError(bm, b.runTx(side.op))
				}
				bm.ResetTimer()
				for range bm.N {
					if err := b.runTx(side.op); err != nil {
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
}
