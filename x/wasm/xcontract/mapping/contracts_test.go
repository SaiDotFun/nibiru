package mapping_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// loadContract instantiates the contract built at the path in env and
// imports records into it. A record whose key instantiate already wrote must
// hold the same JSON or bytes. Skips when env is unset: built contracts are
// not committed.
func loadContract(
	t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context, env string,
	instantiate any, run func(mapping.Sink) error,
) sdk.AccAddress {
	path := os.Getenv(env)
	if path == "" {
		t.Skipf("set %s to a built contract", env)
	}
	code, err := os.ReadFile(path)
	require.NoError(t, err)
	gov := wasmkeeper.NewGovPermissionKeeper(&nibiru.WasmKeeper)
	creator := authtypes.NewModuleAddress("m16-" + env)
	codeID, _, err := gov.Create(ctx, creator, code, &wasmtypes.AccessConfig{Permission: wasmtypes.AccessTypeNobody})
	require.NoError(t, err)
	msg, err := json.Marshal(instantiate)
	require.NoError(t, err)
	addr, _, err := gov.Instantiate(ctx, codeID, creator, nil, msg, env, nil)
	require.NoError(t, err)
	require.NoError(t, run(func(key, value []byte) error {
		if have := nibiru.WasmKeeper.QueryRaw(ctx, addr, key); have != nil {
			if !bytes.Equal(have, value) && !jsonEqual(have, value) {
				return fmt.Errorf("instantiate wrote %q = %s, mapping has %s", key, have, value)
			}
			return nil
		}
		return nibiru.WasmKeeper.ImportXContractState(ctx, addr, key, value)
	}))
	return addr
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && fmt.Sprint(x) == fmt.Sprint(y)
}

func query[T any](t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context, addr sdk.AccAddress, msg string) T {
	bz, err := nibiru.WasmKeeper.QuerySmart(ctx, addr, []byte(msg))
	require.NoError(t, err, msg)
	var out T
	require.NoError(t, json.Unmarshal(bz, &out), string(bz))
	return out
}

// TestXBankReadsMappedRecords: x-bank (m14) answers balance, wei balance and
// supply queries from the mapped records exactly as the Go keeper does.
// M16_XBANK_WASM: cargo build --release --target wasm32-unknown-unknown -p x-bank
func TestXBankReadsMappedRecords(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	ctx, del, _ := populate(t, nibiru, ctx)
	bank := ctx.KVStore(nibiru.UnsafeFindStoreKey("bank"))
	policy := mapping.BankPolicy{Authority: mapping.GovModuleAddr.String(), SendEnabled: map[string]bool{}, Blocked: []string{}}
	params := nibiru.BankKeeper.GetParams(ctx)
	policy.DefaultSendEnabled = params.DefaultSendEnabled
	addr := loadContract(t, nibiru, ctx, "M16_XBANK_WASM",
		map[string]any{"policy": policy, "minters": []any{}},
		func(out mapping.Sink) error { _, err := mapping.MapBank(bank, []string{}, out); return err })

	type coin struct{ Denom, Amount string }
	checked := 0
	nibiru.BankKeeper.IterateAllBalances(ctx, func(a sdk.AccAddress, c sdk.Coin) bool {
		got := query[coin](t, nibiru, ctx, addr, fmt.Sprintf(`{"balance":{"address":%q,"denom":%q}}`, a.String(), c.Denom))
		require.Equal(t, c.Amount.String(), got.Amount, "%s %s", a, c.Denom)
		checked++
		return false
	})
	require.Greater(t, checked, 5)
	nibiru.BankKeeper.IterateTotalSupply(ctx, func(c sdk.Coin) bool {
		got := query[coin](t, nibiru, ctx, addr, fmt.Sprintf(`{"supply":{"denom":%q}}`, c.Denom))
		require.Equal(t, c.Amount.String(), got.Amount, c.Denom)
		return false
	})
	wei := query[string](t, nibiru, ctx, addr, fmt.Sprintf(`{"wei_balance":{"address":%q}}`, del.String()))
	require.Equal(t, nibiru.BankKeeper.GetWeiBalance(ctx, del).String(), wei)
}

// TestXStakingReadsMappedRecords: x-staking (m8) answers validator and
// delegation queries from the copied Go records.
// M16_XSTAKING_WASM: cargo build --release --target wasm32-unknown-unknown -p x-staking
func TestXStakingReadsMappedRecords(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	ctx, _, _ = populate(t, nibiru, ctx)
	staking := ctx.KVStore(nibiru.UnsafeFindStoreKey("staking"))
	p := nibiru.StakingKeeper.GetParams(ctx)
	addr := loadContract(t, nibiru, ctx, "M16_XSTAKING_WASM",
		map[string]any{"params": map[string]any{
			"unbonding_time": fmt.Sprint(p.UnbondingTime.Nanoseconds()), "max_validators": p.MaxValidators,
			"max_entries": p.MaxEntries, "historical_entries": p.HistoricalEntries,
			"bond_denom": p.BondDenom, "min_commission_rate": p.MinCommissionRate.String(),
		}},
		func(out mapping.Sink) error { _, err := mapping.MapStaking(staking, out); return err })

	type validator struct {
		Tokens          string `json:"tokens"`
		DelegatorShares string `json:"delegator_shares"`
		Jailed          bool   `json:"jailed"`
	}
	for _, v := range nibiru.StakingKeeper.GetAllValidators(ctx) {
		got := query[*validator](t, nibiru, ctx, addr, fmt.Sprintf(`{"validator":{"operator":%q}}`, v.OperatorAddress))
		require.NotNil(t, got, v.OperatorAddress)
		require.Equal(t, v.Tokens.String(), got.Tokens)
		shares, err := sdk.NewDecFromStr(got.DelegatorShares)
		require.NoError(t, err)
		require.True(t, v.DelegatorShares.Equal(shares), "%s vs %s", v.DelegatorShares, shares)
	}
	type delegation struct {
		Shares string `json:"shares"`
	}
	n := 0
	for _, d := range nibiru.StakingKeeper.GetAllDelegations(ctx) {
		got := query[*delegation](t, nibiru, ctx, addr,
			fmt.Sprintf(`{"delegation":{"delegator":%q,"validator":%q}}`, d.DelegatorAddress, d.ValidatorAddress))
		require.NotNil(t, got)
		shares, err := sdk.NewDecFromStr(got.Shares)
		require.NoError(t, err)
		require.True(t, d.Shares.Equal(shares), "%s vs %s", d.Shares, shares)
		n++
	}
	require.GreaterOrEqual(t, n, 4)
}
