package keeper_test

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/rand"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

func replayAddr(i int) sdk.AccAddress {
	addr := make(sdk.AccAddress, 20)
	binary.BigEndian.PutUint64(addr[12:], uint64(i+10000))
	return addr
}

func readKeys(store sdk.KVStore, keys [][]byte) [][]byte {
	out := make([][]byte, len(keys))
	for i, k := range keys {
		out[i] = store.Get(k)
	}
	return out
}

func replayRequest(mode string, set balanceSet) []byte {
	data, err := json.Marshal(struct {
		Mode string `json:"mode"`
		balanceSet
		Count int  `json:"count"`
		Mixed bool `json:"mixed"`
	}{mode, set, len(set.Addresses), false})
	if err != nil {
		panic(err)
	}
	return data
}

// TestRawReplay requires the bank-only overlay to share the outer query view.
func TestRawReplay(t *testing.T) {
	chain, ctx, contract := newReplay(t)
	if !sharedBankOverlay {
		t.Fatal("build with the raw replay overlay")
	}
	storeKey := chain.UnsafeFindStoreKey(bank.StoreKey).(*storetypes.KVStoreKey)
	const denom = "unibi"
	addresses := make([]string, 4096)
	for i := range addresses {
		addr := replayAddr(i)
		addresses[i] = addr.String()
		require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, addr, sdk.NewCoins(sdk.NewInt64Coin(denom, int64(i+1)))))
	}
	rounds, err := strconv.Atoi(os.Getenv("QUERY_MULTI_ROUNDS"))
	require.NoError(t, err)
	require.Positive(t, rounds)
	diag := os.Getenv("QUERY_MULTI_ALLOC") != ""
	rng := rand.New(rand.NewSource(1234))
	enc := json.NewEncoder(os.Stdout)
	for _, count := range []int{1, 16, 64, 128, 512, 1024, 4096} {
		for _, work := range []string{"distinct", "repeat", "partial", "missing", "keys"} {
			set := balanceSet{append([]string(nil), addresses[:count]...), denom}
			var keys [][]byte
			for i := range set.Addresses {
				switch work {
				case "repeat":
					set.Addresses[i] = addresses[0]
				case "partial":
					if i%16 == 0 {
						set.Addresses[i] = "invalid"
					}
				case "missing":
					set.Addresses[i] = replayAddr(i + 4096).String()
				case "keys":
					key := bank.CreatePrefixedAccountStoreKey(replayAddr(i), []byte(denom))
					keys = append(keys, key)
					set.Addresses[i] = base64.StdEncoding.EncodeToString(key)
				}
			}
			modes := []string{"go", "multi", "typed", "kv_one", "kv_batch", "kv_wide"}
			var expected []string
			var expectedBytes [][]byte
			if work == "keys" {
				modes = []string{"go_keys", "bytes_one", "bytes_batch", "bytes_wide", "bytes_echo"}
				expectedBytes = readKeys(ctx.KVStore(storeKey), keys)
			} else {
				expected = readBalances(ctx, chain.BankKeeper, set, false)
			}
			for round := -1; round < rounds; round++ {
				rng.Shuffle(len(modes), func(i, j int) { modes[i], modes[j] = modes[j], modes[i] })
				for _, mode := range modes {
					req := replayRequest(mode, set)
					c, _ := ctx.CacheContext()
					c = c.WithGasMeter(sdk.NewInfiniteGasMeter())
					sample := struct {
						multiSample
						Stats *keeper.BenchKVStats `json:",omitempty"`
						Views uint64               `json:",omitempty"`
					}{multiSample: multiSample{Workload: work, Mode: mode, Count: count, Round: round}}
					if diag {
						sample.Stats = &keeper.BenchKVStats{}
					}
					c = keeper.WithBenchKV(c, contract, storeKey, sample.Stats)
					var before, after runtime.MemStats
					var got []string
					var values [][]byte
					var output []byte
					if diag {
						runtime.ReadMemStats(&before)
					}
					start := time.Now()
					switch mode {
					case "go":
						got = readBalances(c, chain.BankKeeper, set, false)
					case "go_keys":
						values = readKeys(c.KVStore(storeKey), keys)
					default:
						output, err = chain.WasmKeeper.QuerySmart(c, contract, req)
					}
					sample.NS = time.Since(start).Nanoseconds()
					if diag {
						runtime.ReadMemStats(&after)
						sample.Allocs = after.Mallocs - before.Mallocs
						sample.Bytes = after.TotalAlloc - before.TotalAlloc
					}
					sample.Gas = c.GasMeter().GasConsumed()
					require.NoErrorf(t, err, "%s %s %d", work, mode, count)
					if work == "keys" {
						if mode != "go_keys" {
							require.NoError(t, json.Unmarshal(output, &values))
						}
						require.Equalf(t, expectedBytes, values, "%s %d", mode, count)
					} else {
						if mode != "go" {
							require.NoError(t, json.Unmarshal(output, &got))
						}
						require.Equalf(t, expected, got, "%s %s %d", work, mode, count)
					}
					if round >= 0 {
						require.NoError(t, enc.Encode(sample))
					}
				}
			}
		}
	}
}

const sharedBankOverlay = false

func TestRawContract(t *testing.T) {
	chain, ctx, contract := newReplay(t)
	bankKey := chain.UnsafeFindStoreKey(bank.StoreKey).(*storetypes.KVStoreKey)
	addr := replayAddr(1)
	key := bank.CreatePrefixedAccountStoreKey(addr, []byte("unibi"))
	set := balanceSet{[]string{addr.String()}, "unibi"}
	req := replayRequest("kv_one", set)
	_, err := chain.WasmKeeper.QuerySmart(ctx, contract, req)
	require.Error(t, err)
	ctx = keeper.WithBenchKV(ctx, contract, bankKey, nil)
	check := func(c sdk.Context, want string) {
		t.Helper()
		for _, mode := range []string{"kv_one", "kv_batch", "kv_wide"} {
			out, err := chain.WasmKeeper.QuerySmart(c, contract, replayRequest(mode, set))
			require.NoError(t, err)
			require.JSONEq(t, `["`+want+`"]`, string(out))
		}
	}
	check(ctx, "0")
	c, _ := ctx.CacheContext()
	store := c.KVStore(bankKey)
	huge := "340282366920938463463374607431768211456"
	store.Set(key, []byte(huge))
	check(c, huge)
	legacy := sdk.NewInt64Coin("unibi", 123)
	encoded, err := legacy.Marshal()
	require.NoError(t, err)
	store.Set(key, encoded)
	check(c, "123")
	store.Set(key, []byte("corrupt"))
	_, err = chain.WasmKeeper.QuerySmart(c, contract, req)
	require.Error(t, err)
	check(ctx, "0")
}
