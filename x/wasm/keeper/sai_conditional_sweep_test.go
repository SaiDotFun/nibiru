package keeper_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// TestSaiConditionalSweep runs the actual Pulse registry and Perp through
// Nibiru's EndBlocker. Use -short for a two-replay smoke test, or the
// following command for 100 replays from each scenario's starting state.
//
// SAI_SWEEP_ARTIFACTS=/absolute/path/to/artifacts go test ./x/wasm/keeper -run '^TestSaiConditionalSweep$' -count=1 -v
func TestSaiConditionalSweep(t *testing.T) {
	dir := os.Getenv("SAI_SWEEP_ARTIFACTS")
	if dir == "" {
		t.Skip("set SAI_SWEEP_ARTIFACTS to the directory containing the Sai Wasm build")
	}
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	owner := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	trader := sdk.MustAccAddressFromBech32(testutil.ADDR_GUARD_CREAM)
	oracle, perp, pulse, _, _ := deploySweepContracts(t, chain, ctx, owner, loadSweepArtifacts(t, dir), 17, true)
	exec := func(addr sdk.AccAddress, msg string) {
		t.Helper()
		executePulseArtifact(t, chain, ctx, owner, addr, json.RawMessage(msg))
	}
	advance := func() {
		ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1).WithBlockTime(ctx.BlockTime().Add(time.Second))
	}
	price := func(mark int, source time.Time) {
		t.Helper()
		exec(oracle, fmt.Sprintf(`{"set_prices_with_source_time":{"prices":[[1,"1",%d],[2,"%d",%d]]}}`,
			source.UnixMilli(), mark, source.UnixMilli()))
	}
	placeAt := func(market, n int, kind string, target int) {
		t.Helper()
		const collateral = 100_000_000
		require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, trader,
			sdk.NewCoins(sdk.NewInt64Coin("uusd", int64(n*collateral)))))
		msg := fmt.Sprintf(`{"open_trade":{
            "market_index":"MarketIndex(%d)","leverage":"2","long":true,"trade_type":%q,
            "open_price":"%d","tp":"%d","sl":"%d","slippage_p":"0.005","is_evm_origin":false,
            "collateral_amount":"%d"}}`, market, kind, target, target+2, target-2, collateral)
		for range n {
			executePulseArtifact(t, chain, ctx, trader, perp, json.RawMessage(msg), sdk.NewInt64Coin("uusd", collateral))
		}
	}
	place := func(n int, kind string, target int) { placeAt(0, n, kind, target) }
	configure := func(cap int) {
		t.Helper()
		exec(perp, fmt.Sprintf(`{"admin":{"configure_conditional_sweep":{"enabled":true,"max_attempts":%d,"markets":[0]}}}`, cap))
	}
	end := func(name string, calls int, action string, first, count int) {
		t.Helper()
		events := measureSweepEndBlock(t, chain, ctx, name, calls)
		outcomes := testutil.FindAbciEventsOfType(events, "wasm-sai/perp/conditional_outcome")
		require.Len(t, outcomes, count, name)
		for i, outcome := range outcomes {
			attrs := eventAttributes(outcome)
			require.Equal(t, perp.String(), attrs["_contract_address"])
			require.Equal(t, trader.String(), attrs["trader"])
			require.Equal(t, fmt.Sprint(first+i), attrs["trade_index"], name)
			require.NotEmpty(t, attrs["revision"])
			if action == "unknown" {
				require.Equal(t, "failed", attrs["status"])
			} else {
				require.Equal(t, "filled", attrs["status"], "%s %v", name, attrs)
			}
			require.Equal(t, action, attrs["order_type"])
		}
		advance()
	}

	waiting := func(name string, count int) {
		t.Helper()
		events := measureSweepEndBlock(t, chain, ctx, name, 1)
		require.True(t, hasWasmEventAttribute(events, perp.String(), "conditional_waiting", fmt.Sprint(count)))
		require.True(t, hasWasmEventAttribute(events, perp.String(), "conditional_attempts", "0"))
		require.Empty(t, testutil.FindAbciEventsOfType(events, "wasm-sai/perp/conditional_outcome"))
	}
	initial := ctx
	const orders = 5
	// Read the authoritative trade rows, independently of the hook events.
	check := func(kind string, opened, closed int) {
		t.Helper()
		for i := range orders {
			raw, err := chain.WasmKeeper.QuerySmart(ctx, perp, []byte(fmt.Sprintf(`{"get_trade_raw":{"trader":%q,"index":%d}}`, trader.String(), i)))
			require.NoError(t, err)
			var row struct {
				Kind string `json:"trade_type"`
				Open bool   `json:"is_open"`
			}
			require.NoError(t, json.Unmarshal(raw, &row))
			want := kind
			if i < opened {
				want = "trade"
			}
			require.Equal(t, want, row.Kind, "trade %d at height %d", i, ctx.BlockHeight())
			require.Equal(t, i >= closed, row.Open, "trade %d at height %d", i, ctx.BlockHeight())
		}
	}
	// Replay the two BTC/USDC limit crossings from nibiru-testnet-2.
	// Quotes are from committed block_results at H-2 and H. H-1 had no
	// oracle update. Use local oracle IDs, timestamps, fees and liquidity.
	for _, tc := range []struct {
		height                      int
		before, after, usdc, target string
		collateral                  int64
	}{
		{17054358, "46948.949999999997", "46938.714999999997", "1.000445", "46919.60", 600000},
		{17054621, "46904.150000000001", "46898.849999999999", "1.000435", "46881.65", 570000},
	} {
		ctx, _ = initial.CacheContext()
		quote := func(btc string) {
			t.Helper()
			ms := ctx.BlockTime().UnixMilli()
			exec(oracle, fmt.Sprintf(`{"set_prices_with_source_time":{"prices":[[1,%q,%d],[2,%q,%d]]}}`, tc.usdc, ms, btc, ms))
		}
		quote(tc.before)
		coin := sdk.NewInt64Coin("uusd", tc.collateral)
		require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, trader, sdk.NewCoins(coin)))
		msg := fmt.Sprintf(`{"open_trade":{"market_index":"MarketIndex(16)","leverage":"20","long":true,"trade_type":"limit","open_price":%q,"slippage_p":"0.005","is_evm_origin":false,"collateral_amount":"%d"}}`, tc.target, tc.collateral)
		executePulseArtifact(t, chain, ctx, trader, perp, json.RawMessage(msg), coin)
		exec(perp, `{"admin":{"backfill_conditional_index":{"limit":50}}}`)
		exec(perp, `{"admin":{"configure_conditional_sweep":{"enabled":false,"max_attempts":4,"markets":[16]}}}`)
		preview := func(count int) {
			t.Helper()
			raw, err := chain.WasmKeeper.QuerySmart(ctx, perp, []byte(`{"conditional_candidates":{}}`))
			require.NoError(t, err)
			var rows []json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &rows))
			require.Len(t, rows, count)
		}
		advance()
		preview(0)
		advance()
		quote(tc.after)
		preview(1)
		exec(perp, `{"admin":{"configure_conditional_sweep":{"enabled":true,"max_attempts":4,"markets":[16]}}}`)
		exec(pulse, `{"resume":{}}`)
		exec(pulse, `{"set_conditional_order_sweep":{"enabled":true}}`)
		end(fmt.Sprintf("testnet_touch_%d", tc.height), 1, "limit_open", 0, 1)
		preview(0)
	}

	// Exercise the full allowlist with 128 dormant orders and 16 equal
	// targets. A four-slot budget must reach every market in four blocks.
	ctx, _ = initial.CacheContext()
	markAll := func(mark int) {
		t.Helper()
		quotes := [][]any{{1, "1", ctx.BlockTime().UnixMilli()}}
		for i := range 16 {
			quotes = append(quotes, []any{i + 2, fmt.Sprint(mark), ctx.BlockTime().UnixMilli()})
		}
		executePulseArtifact(t, chain, ctx, owner, oracle, map[string]any{"set_prices_with_source_time": map[string]any{"prices": quotes}})
	}
	markAll(101)
	for i := range 16 {
		placeAt(i, 1, "limit", 100)
	}
	for i := range 16 {
		placeAt(i, 8, "limit", 95)
	}
	for range 3 {
		exec(perp, `{"admin":{"backfill_conditional_index":{"limit":50}}}`)
	}
	exec(perp, `{"admin":{"configure_conditional_sweep":{"enabled":true,"max_attempts":4,"markets":[0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15]}}}`)
	exec(pulse, `{"resume":{}}`)
	exec(pulse, `{"set_conditional_order_sweep":{"enabled":true}}`)
	advance()
	end("wide_off_side", 1, "", 0, 0)
	markAll(100)
	for i := range 4 {
		end(fmt.Sprintf("wide_fill_%d", i+1), 1, "limit_open", 4*i, 4)
	}
	end("wide_drained", 1, "", 0, 0)

	// A gap from 101 to 103 exceeds the 102 stop's 0.5% slippage.
	// Although that child fails first, the following 103 stops can fill.
	ctx, _ = initial.CacheContext()
	place(4, "stop", 103)
	advance()
	place(1, "stop", 102)
	exec(perp, `{"admin":{"backfill_conditional_index":{"limit":50}}}`)
	configure(4)
	exec(pulse, `{"resume":{}}`)
	exec(pulse, `{"set_conditional_order_sweep":{"enabled":true}}`)
	advance()
	price(103, ctx.BlockTime())
	mixed := measureSweepEndBlock(t, chain, ctx, "failed_head", 1)
	outcomes := testutil.FindAbciEventsOfType(mixed, "wasm-sai/perp/conditional_outcome")
	require.Len(t, outcomes, 4)
	for i, id := range []string{"4", "0", "1", "2"} {
		attrs := eventAttributes(outcomes[i])
		require.Equal(t, id, attrs["trade_index"])
		if i == 0 {
			require.Equal(t, "failed", attrs["status"])
		} else {
			require.Equal(t, "filled", attrs["status"])
		}
	}
	check("stop", 3, 0)

	ctx, _ = initial.CacheContext()
	place(orders, "limit", 100)
	check("limit", 0, 0)
	exec(perp, `{"admin":{"backfill_conditional_index":{"limit":50}}}`)
	configure(4)
	exec(pulse, `{"resume":{}}`)
	armed := ctx.BlockTime()
	end("disabled", 0, "", 0, 0)
	exec(pulse, `{"set_conditional_order_sweep":{"enabled":true}}`)
	// Run another branch where settlement, a snapshot, a requested
	// market fill and a four-order sweep are all due at height three.
	quiet := ctx
	ctx, _ = quiet.CacheContext()
	exec(pulse, `{"set_market_order_fills":{"enabled":true}}`)
	exec(pulse, `{"update_config":{"interval":3}}`)
	exec(pulse, fmt.Sprintf(`{"set_fee_settlement_schedule":{"perp_addr":%q,"group_indices":[0],"block_interval":3,"block_offset":0}}`, perp.String()))
	place(1, "trade", 101)
	end("pending_market", 1, "", 0, 0)
	price(100, ctx.BlockTime())
	combined := measureSweepEndBlock(t, chain, ctx, "combined", 4)
	var sequence []string
	for _, event := range combined {
		switch event.Type {
		case "wasm-sai/pulse/vault_snapshot", "wasm-sai/perp/market_order_filled", "wasm-sai/perp/conditional_outcome":
			sequence = append(sequence, event.Type)
		}
	}
	require.Equal(t, []string{
		"wasm-sai/pulse/vault_snapshot", "wasm-sai/perp/market_order_filled",
		"wasm-sai/perp/conditional_outcome", "wasm-sai/perp/conditional_outcome",
		"wasm-sai/perp/conditional_outcome", "wasm-sai/perp/conditional_outcome",
	}, sequence)
	check("limit", 4, 0)
	ctx = quiet
	end("off_side", 1, "", 0, 0)
	// A stale touch may advance the fairness cursor. Keep this branch
	// separate from the FIFO check on a fresh first touch below.
	parent := ctx
	ctx, _ = ctx.CacheContext()
	price(100, armed)
	waiting("stale_source", orders)
	check("limit", 0, 0)
	ctx = parent
	price(100, ctx.BlockTime())
	end("four_limit_entries", 1, "limit_open", 0, 4)
	check("limit", 4, 0)
	// A reversal must leave the fifth order pending despite its earlier touch.
	price(101, ctx.BlockTime())
	end("reversal", 1, "", 0, 0)
	check("limit", 4, 0)
	price(100, ctx.BlockTime())
	end("last_limit_entry", 1, "limit_open", 4, 1)
	check("limit", 5, 0)
	price(102, ctx.BlockTime())
	end("four_take_profits", 1, "tp_close", 0, 4)
	check("limit", 5, 4)
	end("last_take_profit", 1, "tp_close", 4, 1)
	check("limit", 5, 5)
	deposit := func() string {
		t.Helper()
		raw, err := chain.WasmKeeper.QuerySmart(ctx, perp, []byte(fmt.Sprintf(`{"get_user_deposit":{"user":%q}}`, trader.String())))
		require.NoError(t, err)
		var amount string
		require.NoError(t, json.Unmarshal(raw, &amount))
		return amount
	}
	settled := deposit()
	require.NotEqual(t, "0", settled)
	end("empty", 1, "", 0, 0)
	check("limit", 5, 5)
	require.Equal(t, settled, deposit(), "an empty replay must not pay another settlement")

	// Fork the same book for each cap. All stop orders cross on the same
	// oracle update. With 32 fills the next update closes all 32 via SL.
	ctx, _ = initial.CacheContext()
	place(32, "stop", 102)
	exec(perp, `{"admin":{"backfill_conditional_index":{"limit":50}}}`)
	exec(pulse, `{"resume":{}}`)
	exec(pulse, `{"set_conditional_order_sweep":{"enabled":true}}`)
	stopArmed := ctx.BlockTime()
	advance()
	unpriced := ctx
	ctx, _ = unpriced.CacheContext()
	configure(32)
	price(102, stopArmed)
	waiting("stale_stop_32", 32)
	ctx, _ = unpriced.CacheContext()
	configure(32)
	price(103, ctx.BlockTime())
	end("slippage_stop_32", 1, "unknown", 0, 32)
	ctx = unpriced
	price(102, ctx.BlockTime())
	book := ctx
	for _, cap := range []int{1, 2, 4, 8, 16, 32} {
		ctx, _ = book.CacheContext()
		configure(cap)
		end(fmt.Sprintf("stop_cap_%d", cap), 1, "stop_open", 0, cap)
	}
	price(100, ctx.BlockTime())
	end("stop_loss_32", 1, "sl_close", 0, 32)
}

// Observe SDK gas charged back to the parent by dispatchMsgWithGasLimit.
// This distinguishes a real limited child from a successful unmetered call.
type sweepGasMeter struct {
	sdk.GasMeter
	children []sdk.Gas
}

func (m *sweepGasMeter) ConsumeGas(amount sdk.Gas, descriptor string) {
	if descriptor == "From limited Sub-Message" || descriptor == "Sub-Message OutOfGas panic" {
		m.children = append(m.children, amount)
	}
	m.GasMeter.ConsumeGas(amount, descriptor)
}

// Each sample starts from the same parent store. Publish only the final
// sample. Timing excludes setup, state checks, serialization and commit.
func measureSweepEndBlock(t *testing.T, chain *app.NibiruApp, ctx sdk.Context, name string, calls int) []abci.Event {
	t.Helper()
	samples := 100
	if testing.Short() {
		samples = 2
	}
	elapsed := make([]time.Duration, samples)
	var gas uint64
	var peakChild sdk.Gas
	var events []abci.Event
	for i := range samples {
		cached, write := ctx.CacheContext()
		meter := &sweepGasMeter{GasMeter: sdk.NewInfiniteGasMeter()}
		cached = cached.WithGasMeter(meter)
		start := time.Now()
		got := chain.EndBlocker(cached, sdk.RequestEndBlock{Height: ctx.BlockHeight()}).Events
		elapsed[i] = time.Since(start)
		consumed := meter.GasConsumed()
		if i == 0 {
			events, gas = got, consumed
			require.Len(t, meter.children, len(testutil.FindAbciEventsOfType(got, "wasm-sai/perp/conditional_outcome")), name)
			for _, v := range meter.children {
				peakChild = max(peakChild, v)
			}
			require.Less(t, peakChild, sdk.Gas(2_000_000), name)
			assertWasmBlockHookSummary(t, events, "end_block", calls, nil)
		} else {
			require.Equal(t, gas, consumed, name)
			require.Equal(t, events, got, name)
		}
		if i == samples-1 {
			write()
		}
	}
	slices.Sort(elapsed)
	var size int
	for _, event := range events {
		size += event.Size()
	}
	percentile := func(p int) time.Duration { return elapsed[(samples*p+99)/100-1] }
	t.Logf("scenario=%s height=%d samples=%d sdk_gas=%d peak_child_gas=%d event_proto_bytes=%d p50=%s p95=%s p99=%s max=%s",
		name, ctx.BlockHeight(), samples, gas, peakChild, size,
		percentile(50), percentile(95), percentile(99), percentile(100))
	return events
}

type sweepArtifact struct {
	code   []byte
	sha256 string
}

func loadSweepArtifacts(t *testing.T, dir string) map[string]sweepArtifact {
	t.Helper()
	artifacts := make(map[string]sweepArtifact)
	for _, name := range []string{"vault_token_minter", "oracle", "perp", "vault", "sai_pulse"} {
		code, err := os.ReadFile(filepath.Join(dir, name+".wasm"))
		require.NoError(t, err)
		hash := fmt.Sprintf("%x", sha256.Sum256(code))
		t.Logf("artifact %s.wasm bytes=%d sha256=%s", name, len(code), hash)
		require.LessOrEqual(t, len(code), int(wasmtypes.MaxWasmSize))
		artifacts[name] = sweepArtifact{code: code, sha256: hash}
	}
	return artifacts
}

func deploySweepContracts(t *testing.T, chain *app.NibiruApp, ctx sdk.Context, owner sdk.AccAddress, artifacts map[string]sweepArtifact, marketCount int, historicalCross bool) (oracle, perp, pulse, vault, minter sdk.AccAddress) {
	t.Helper()
	store := func(name string) uint64 {
		t.Helper()
		msg := wasmtypes.MsgStoreCodeFixture(func(m *wasmtypes.MsgStoreCode) { m.Sender, m.WASMByteCode = owner.String(), artifacts[name].code })
		result, err := chain.MsgServiceRouter().Handler(msg)(ctx, msg)
		require.NoError(t, err, name)
		var resp wasmtypes.MsgStoreCodeResponse
		require.NoError(t, chain.AppCodec().Unmarshal(result.Data, &resp))
		return resp.CodeID
	}
	minterCode := store("vault_token_minter")
	minterAddr := keeper.BuildContractAddressClassic(minterCode, 1)
	_, err := chain.SudoKeeper.UpdateRoleMembers(ctx, &sudo.MsgUpdateRoleMembers{
		Sender: owner.String(), Role: sudo.RoleTFOper, Add: []string{minterAddr.String()},
	})
	require.NoError(t, err)
	minter = instantiatePulseArtifact(t, chain, ctx, owner, minterCode, map[string]any{"denom": "shares", "owner": owner.String()})
	require.Equal(t, minterAddr, minter)
	oracle = instantiatePulseArtifact(t, chain, ctx, owner, store("oracle"), map[string]any{"owner": owner.String(), "expiration_time": 1000})
	markets := map[string]any{}
	for i := range marketCount {
		markets[fmt.Sprintf("MarketIndex(%d)", i)] = map[string]any{
			"base": fmt.Sprintf("TokenIndex(%d)", i+2), "quote": "TokenIndex(0)", "spread_p": "0", "group_index": "GroupIndex(0)", "fee_index": "FeeIndex(0)",
		}
	}
	// Separate BTC/USDC cross for the historical two-leg quote replay.
	if historicalCross {
		markets["MarketIndex(16)"] = map[string]any{
			"base": "TokenIndex(2)", "quote": "TokenIndex(1)", "spread_p": "0", "group_index": "GroupIndex(0)", "fee_index": "FeeIndex(0)",
		}
	}
	perp = instantiatePulseArtifact(t, chain, ctx, owner, store("perp"), map[string]any{
		"owner": owner.String(), "oracle_address": oracle.String(), "markets": markets,
	})
	vault = instantiatePulseArtifact(t, chain, ctx, owner, store("vault"), map[string]any{
		"name": "Sweep test vault", "symbol": "SLP", "collateral_denom": "uusd",
		"owner": owner.String(), "manager": owner.String(), "admin": owner.String(),
		"open_trades_pnl_feed": perp.String(), "perp_contract": perp.String(), "oracle": oracle.String(),
		"vault_token_minter_contract": minter.String(), "min_lock_duration": 1,
		"max_open_pnl_markdown_pct": "0.05", "max_daily_share_value_loss_pct": "0.10",
		"withdraw_lock_thresholds_percentage":  []string{"0.05", "0.10"},
		"max_supply_increase_daily_percentage": "0.05", "losses_burn_percentage": "0.01",
		"max_discount_percentage": "0.02", "max_discount_threshold_percentage": "1.20",
	})
	executePulseArtifact(t, chain, ctx, owner, minter, map[string]any{"add_minter": map[string]any{"address": vault.String()}})
	liquidity := sdk.NewInt64Coin("uusd", 1_000_000_000_000)
	require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, owner, sdk.NewCoins(liquidity)))
	executePulseArtifact(t, chain, ctx, owner, vault, json.RawMessage(`{"deposit":{}}`), liquidity)
	executePulseArtifact(t, chain, ctx, owner, oracle, map[string]any{"create_permission_group": map[string]any{"addresses": []string{owner.String()}}})
	for _, base := range []string{"usdc", "btc"} {
		executePulseArtifact(t, chain, ctx, owner, oracle, map[string]any{"create_token": map[string]any{"base": base, "permission_group": 1}})
	}
	executePulseArtifact(t, chain, ctx, owner, oracle, json.RawMessage(`{"set_prices":{"prices":[[1,"1"],[2,"101"]]}}`))
	for _, msg := range []string{
		`{"update_collaterals":{"collaterals":{"TokenIndex(1)":{"name":"usdc","is_active":true,"denom":"uusd"}}}}`,
		`{"set_groups":{"groups":{"GroupIndex(0)":{"group":{"name":"default","min_leverage":"1","max_leverage":"100"},"fee_per_block":"0","fee_exponent":"1","max_oi":"1000000000000"}}}}`,
		`{"set_borrowing_pair_params":{"collateral_index":"TokenIndex(1)","market_index":"MarketIndex(0)","group_index":"GroupIndex(0)","fee_per_block":"0","fee_exponent":"1","max_oi":"1000000000000"}}`,
		`{"update_pair_depths":{"pair_depths":{"MarketIndex(0)":{"one_percent_depth_above_usd":"0","one_percent_depth_below_usd":"0","exponent":"1"}}}}`,
		`{"set_fees":{"fees":{"FeeIndex(0)":{"open_fee_p":"0.001","close_fee_p":"0.001","trigger_order_fee_p":"0","min_position_size_usd":"1"}}}}`,
		`{"update_fee_tiers":{"fee_tiers":[{"fee_multiplier":"0.975","points_treshold":"6000000"},
            {"fee_multiplier":"0.95","points_treshold":"20000000"},
            {"fee_multiplier":"0.925","points_treshold":"50000000"},
            {"fee_multiplier":"0.9","points_treshold":"100000000"},
            {"fee_multiplier":"0.85","points_treshold":"250000000"},
            {"fee_multiplier":"0.8","points_treshold":"400000000"},
            {"fee_multiplier":"0.7","points_treshold":"1000000000"},
            {"fee_multiplier":"0.6","points_treshold":"2000000000"}]}}`,
		`{"update_trading_activated":{"trading_activated":"activated"}}`,
		`{"update_vault_closing_fee":{"closing_fee":"0.0069"}}`,
		fmt.Sprintf(`{"update_vault_address":{"group_index":"GroupIndex(0)","collateral_index":"TokenIndex(1)","vault_address":%q}}`, vault.String()),
		`{"update_market_order_config":{"fill_at_next_oracle_price":true,"require_price_source_time":true}}`,
	} {
		executePulseArtifact(t, chain, ctx, owner, perp, map[string]any{"admin": json.RawMessage(msg)})
	}
	for i := 1; i < marketCount; i++ {
		executePulseArtifact(t, chain, ctx, owner, oracle, map[string]any{"create_token": map[string]any{"base": fmt.Sprintf("asset%d", i), "permission_group": 1}})
		for _, msg := range []string{
			fmt.Sprintf(`{"set_borrowing_pair_params":{"collateral_index":"TokenIndex(1)","market_index":"MarketIndex(%d)","group_index":"GroupIndex(0)","fee_per_block":"0","fee_exponent":"1","max_oi":"1000000000000"}}`, i),
			fmt.Sprintf(`{"update_pair_depths":{"pair_depths":{"MarketIndex(%d)":{"one_percent_depth_above_usd":"0","one_percent_depth_below_usd":"0","exponent":"1"}}}}`, i),
		} {
			executePulseArtifact(t, chain, ctx, owner, perp, map[string]any{"admin": json.RawMessage(msg)})
		}
	}
	pulse = instantiatePulseArtifact(t, chain, ctx, owner, store("sai_pulse"), map[string]any{
		"owner": owner.String(), "slp_addrs": []string{vault.String()}, "interval": 500,
		"fee_settlement_config": map[string]any{"perp_addr": perp.String(), "group_indices": []int{}, "block_interval": 10, "block_offset": 3},
	})
	_, err = chain.SudoKeeper.EditWasmBlockHooksContract(ctx, &sudo.MsgEditSudoers{
		Sender: owner.String(), Action: string(sudo.EditWasmBlockHooksContract), Contracts: []string{pulse.String()},
	})
	require.NoError(t, err)
	return
}
