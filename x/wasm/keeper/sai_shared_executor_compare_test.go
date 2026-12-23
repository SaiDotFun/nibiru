//go:build wasmbench

package keeper_test

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const saiSweepAttempts = 128

// All-time notional weights from the Homebox conditional sweep replay, in
// descending market order. The replay uses these to allocate a synthetic book.
var saiMarketWeights = [...]int{
	100007915, 61446002, 35327855, 33935630, 33804457, 31048058, 21532197, 21445506,
	18017854, 16135856, 13039685, 10684202, 8094334, 8033326, 7970176, 7726487,
	7554228, 7383635, 7287101, 7264332, 6854467, 6181779, 4832119, 4664177,
	4093046, 4080506, 4053351, 3315813, 2645714, 2573952, 2156484, 2094652,
	1901139, 1851375, 1406887, 1311675, 1257493, 1175355, 947059, 576439,
	567193, 480934, 444170, 400023, 358937, 325685, 318326, 309885,
}

type saiSweepWorkload struct {
	name          string
	markets       int
	close, reject bool
}

var saiSweepWorkloads = []saiSweepWorkload{
	{name: "w1", markets: 48},
	{name: "w2", markets: 1, close: true},
	{name: "w3", markets: 1, close: true, reject: true},
}

type saiSweepFixture struct {
	ctx                                        sdk.Context
	perp, vault, trader, oracle, pulse, minter sdk.AccAddress
	want                                       []string
}

func saiSweepArtifactDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("SAI_SWEEP_ARTIFACTS")
	if dir == "" {
		t.Skip("set SAI_SWEEP_ARTIFACTS to the directory containing the 48-market Sai Wasm build")
	}
	limit := wasmtypes.MaxWasmSize
	wasmtypes.MaxWasmSize = 3 * 1024 * 1024
	t.Cleanup(func() { wasmtypes.MaxWasmSize = limit })
	return dir
}

func setupSaiSweep(t *testing.T, chain *app.NibiruApp, ctx sdk.Context, artifacts map[string]sweepArtifact, scenario saiSweepWorkload) saiSweepFixture {
	t.Helper()

	ctx = ctx.WithBlockTime(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
	owner := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	trader := sdk.MustAccAddressFromBech32(testutil.ADDR_GUARD_CREAM)
	oracle, perp, pulse, vault, minter := deploySweepContracts(t, chain, ctx, owner, artifacts, scenario.markets, false)
	exec := func(addr sdk.AccAddress, msg string) {
		executePulseArtifact(t, chain, ctx, owner, addr, json.RawMessage(msg))
	}
	advance := func(blocks int64) {
		ctx = ctx.WithBlockHeight(ctx.BlockHeight() + blocks).
			WithBlockTime(ctx.BlockTime().Add(time.Duration(blocks) * time.Second))
	}
	markets := make([]int, scenario.markets)
	for i := range markets {
		markets[i] = i
	}
	price := func(mark int) {
		source := ctx.BlockTime().UnixMilli()
		prices := [][3]any{{1, "1", source}}
		for _, market := range markets {
			prices = append(prices, [3]any{market + 2, strconv.Itoa(mark), source})
		}
		executePulseArtifact(t, chain, ctx, owner, oracle, map[string]any{
			"set_prices_with_source_time": map[string]any{"prices": prices},
		})
	}
	exec(perp, `{"admin":{"configure_conditional_batch":{"batch":true,"net_vault":false}}}`)
	exec(perp, `{"admin":{"backfill_conditional_index":{"limit":50}}}`)
	marketJSON, err := json.Marshal(markets)
	require.NoError(t, err)
	exec(perp, fmt.Sprintf(`{"admin":{"configure_conditional_sweep":{"enabled":true,"max_attempts":%d,"markets":%s}}}`, saiSweepAttempts, marketJSON))
	exec(pulse, `{"resume":{}}`)
	exec(pulse, `{"set_conditional_order_sweep":{"enabled":true}}`)
	price(101)
	require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, trader,
		sdk.NewCoins(sdk.NewInt64Coin("uusd", int64(saiSweepAttempts)*100_000_000))))
	distribution := allocateOrders(saiSweepAttempts, saiMarketWeights[:scenario.markets])
	for market, count := range distribution {
		for i := range count {
			long, exits := true, ""
			if scenario.close {
				long, exits = i == count-1, `,"sl":"105"`
				if long {
					exits = `,"tp":"105"`
				}
			}
			msg := fmt.Sprintf(`{"open_trade":{"market_index":"MarketIndex(%d)","leverage":"5","long":%t,"trade_type":"limit","open_price":"100","slippage_p":"0.005","is_evm_origin":false,"collateral_amount":"100000000"%s}}`, market, long, exits)
			executePulseArtifact(t, chain, ctx, trader, perp, json.RawMessage(msg), sdk.NewInt64Coin("uusd", 100_000_000))
		}
	}
	advance(1)
	price(100)
	want := filledStatuses(saiSweepAttempts)
	if scenario.close {
		events := chain.EndBlocker(ctx, sdk.RequestEndBlock{Height: ctx.BlockHeight()}).Events
		require.Equal(t, want, outcomeStatuses(events))
		if scenario.reject {
			exec(vault, `{"update_max_daily_balance_loss_pct":{"new_value":"0"}}`)
			exec(vault, `{"update_max_daily_share_value_loss_pct":{"new_value":"0"}}`)
			want[len(want)-1] = "failed"
		}
		advance(1001)
		price(105)
	}
	return saiSweepFixture{ctx: ctx, perp: perp, vault: vault, trader: trader, oracle: oracle, pulse: pulse, minter: minter, want: want}
}

// One order per market, then allocate by largest remainder.
func allocateOrders(count int, weights []int) []int {
	distribution := make([]int, len(weights))
	remainder := make([]int, len(weights))
	totalWeight := 0
	for _, weight := range weights {
		totalWeight += weight
	}
	extra := count - len(weights)
	left := extra
	for i, weight := range weights {
		part := extra * weight
		whole := part / totalWeight
		distribution[i] = 1 + whole
		remainder[i] = part % totalWeight
		left -= whole
	}
	for range left {
		i := slices.Index(remainder, slices.Max(remainder))
		distribution[i]++
		remainder[i] = -1
	}
	return distribution
}

func filledStatuses(count int) []string {
	statuses := make([]string, count)
	for i := range statuses {
		statuses[i] = "filled"
	}
	return statuses
}

func outcomeStatuses(events []abci.Event) []string {
	var statuses []string
	for _, event := range testutil.FindAbciEventsOfType(events, "wasm-sai/perp/conditional_outcome") {
		statuses = append(statuses, eventAttributes(event)["status"])
	}
	return statuses
}
