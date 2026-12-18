package keeper_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math/rand"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/wasmext"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

type balanceSet struct {
	Addresses []string `json:"addresses"`
	Denom     string   `json:"denom"`
}

func readBalances(ctx sdk.Context, bank types.BankViewKeeper, set balanceSet, mixed bool) []string {
	results := make([]string, len(set.Addresses))
	for i, address := range set.Addresses {
		if mixed && i%2 == 1 {
			results[i] = bank.GetSupply(ctx, set.Denom).Amount.String()
		} else if addr, err := sdk.AccAddressFromBech32(address); err != nil {
			results[i] = "error"
		} else {
			results[i] = bank.GetBalance(ctx, addr, set.Denom).Amount.String()
		}
	}
	return results
}

type multiSample struct {
	Workload, Mode     string
	Count, Round       int
	NS                 int64
	Gas, Allocs, Bytes uint64
}

func newReplay(t *testing.T) (*app.NibiruApp, sdk.Context, sdk.AccAddress) {
	t.Helper()
	path := os.Getenv("QUERY_MULTI_WASM")
	if path == "" {
		t.Skip("set QUERY_MULTI_WASM to the query-multi-bench release artifact")
	}
	code, err := os.ReadFile(path)
	require.NoError(t, err)
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	owner := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	wk := keeper.NewGovPermissionKeeper(&chain.WasmKeeper)
	id, _, err := wk.Create(ctx, owner, code, nil)
	require.NoError(t, err)
	require.NoError(t, wk.PinCode(ctx, id))
	contract, _, err := wk.Instantiate(ctx, id, owner, nil, []byte("{}"), "query-multi", nil)
	require.NoError(t, err)

	// Neither comparison endpoint is exposed by the application.
	raw := keeper.AcceptListStargateProtoQuerier(wasmext.WasmAcceptedStargateQueries(), chain.GRPCQueryRouter())
	chain.WasmKeeper.DecorateBenchQueries(func(base keeper.WasmVMQueryHandler) keeper.WasmVMQueryHandler {
		return keeper.WasmVMQueryHandlerFn(func(c sdk.Context, caller sdk.AccAddress, q wvm.QueryRequest) ([]byte, error) {
			if bytes.HasPrefix(q.Custom, []byte(`{"bench_`)) {
				var extra struct {
					Raw   *wvm.StargateQuery `json:"bench_raw"`
					Typed *balanceSet        `json:"bench_balances"`
				}
				if err := json.Unmarshal(q.Custom, &extra); err != nil {
					return nil, err
				}
				if extra.Raw != nil {
					return raw(c, extra.Raw)
				}
				if extra.Typed != nil {
					return json.Marshal(readBalances(c, chain.BankKeeper, *extra.Typed, false))
				}
			}
			return base.HandleQuery(c, caller, q)
		})
	})

	return chain, ctx, contract
}

// TestQueryMultiReplay compares the same reads in randomized, paired rounds.
// Build the release fixture first and supply its path in QUERY_MULTI_WASM.
func TestQueryMultiReplay(t *testing.T) {
	chain, ctx, contract := newReplay(t)
	var err error
	const denom = "unibi"
	addresses := make([]string, 4096)
	for i := range addresses {
		addr := make(sdk.AccAddress, 20)
		binary.BigEndian.PutUint64(addr[12:], uint64(i+10000))
		addresses[i] = addr.String()
		require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, addr, sdk.NewCoins(sdk.NewInt64Coin(denom, int64(i+1)))))
	}
	rounds := 1
	if s := os.Getenv("QUERY_MULTI_ROUNDS"); s != "" {
		rounds, err = strconv.Atoi(s)
		require.NoError(t, err)
		require.Positive(t, rounds)
	}
	alloc := os.Getenv("QUERY_MULTI_ALLOC") != ""
	rng := rand.New(rand.NewSource(1234))
	enc := json.NewEncoder(os.Stdout)
	for _, count := range []int{1, 16, 64, 128, 512, 1024, 4096} {
		for _, workload := range []string{"distinct", "repeat", "mixed", "partial"} {
			set := balanceSet{append([]string(nil), addresses[:count]...), denom}
			mixed := workload == "mixed"
			for i := range set.Addresses {
				if workload == "repeat" {
					set.Addresses[i] = addresses[0]
				}
				if workload == "partial" && i%16 == 0 {
					set.Addresses[i] = "invalid"
				}
			}
			want := readBalances(ctx, chain.BankKeeper, set, mixed)
			modes := []string{"go", "bank", "stargate", "raw", "multi"}
			if !mixed {
				modes = append(modes, "typed")
			}
			for round := -1; round < rounds; round++ {
				rng.Shuffle(len(modes), func(i, j int) { modes[i], modes[j] = modes[j], modes[i] })
				for _, mode := range modes {
					req, err := json.Marshal(map[string]any{"mode": mode, "addresses": set.Addresses, "denom": denom, "count": count, "mixed": mixed})
					require.NoError(t, err)
					c, _ := ctx.CacheContext()
					c = c.WithGasMeter(sdk.NewInfiniteGasMeter())
					sample := multiSample{Workload: workload, Mode: mode, Count: count, Round: round}
					var before, after runtime.MemStats
					var output []byte
					var got []string
					if alloc {
						runtime.ReadMemStats(&before)
					}
					start := time.Now()
					if mode == "go" {
						got = readBalances(c, chain.BankKeeper, set, mixed)
					} else {
						output, err = chain.WasmKeeper.QuerySmart(c, contract, req)
					}
					sample.NS = time.Since(start).Nanoseconds()
					if alloc {
						runtime.ReadMemStats(&after)
						sample.Allocs = after.Mallocs - before.Mallocs
						sample.Bytes = after.TotalAlloc - before.TotalAlloc
					}
					sample.Gas = c.GasMeter().GasConsumed()
					require.NoErrorf(t, err, "%s %s %d", workload, mode, count)
					if mode != "go" {
						require.NoError(t, json.Unmarshal(output, &got))
					}
					require.Equalf(t, want, got, "%s %s %d", workload, mode, count)
					if round >= 0 {
						require.NoError(t, enc.Encode(sample))
					}
				}
			}
		}
	}
}
