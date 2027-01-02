package mapping_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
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

// TestXDistributionReadsMappedRecords: x-distribution (m11 as routed on
// m4-stakingnet) takes config, params and pool from the records at
// instantiate, then answers validator rewards, withdraw address and slash
// queries from them as the Go keeper does. Historical rewards and starting
// infos are read only by delegation rewards, which needs the XContract host
// query; m2's staking-family run covers those.
// M16_XDISTRIBUTION_WASM: cargo build --release --target wasm32-unknown-unknown -p x-distribution
func TestXDistributionReadsMappedRecords(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	ctx, del, _ := populate(t, nibiru, ctx)
	store := ctx.KVStore(nibiru.UnsafeFindStoreKey("distribution"))
	bond := nibiru.StakingKeeper.BondDenom(ctx)
	records := map[string][]byte{}
	_, err := mapping.MapDistribution(store, bond, func(k, v []byte) error {
		records[string(k)] = append([]byte{}, v...)
		return nil
	})
	require.NoError(t, err)
	addr := loadContract(t, nibiru, ctx, "M16_XDISTRIBUTION_WASM",
		map[string]json.RawMessage{
			"config": records["config"], "params": records["params"], "community_pool": records["pool"],
		},
		func(out mapping.Sink) error { _, err := mapping.MapDistribution(store, bond, out); return err })

	for _, item := range []struct{ query, key string }{
		{`{"config":{}}`, "config"}, {`{"params":{}}`, "params"}, {`{"community_pool":{}}`, "pool"},
	} {
		got := query[json.RawMessage](t, nibiru, ctx, addr, item.query)
		require.True(t, jsonEqual(got, records[item.key]), "%s: %s vs %s", item.key, got, records[item.key])
	}

	type decCoin struct{ Denom, Amount string }
	sum := func(coins []decCoin) string {
		out := sdk.DecCoins{}
		for _, c := range coins {
			out = out.Add(sdk.NewDecCoinFromDec(c.Denom, sdk.MustNewDecFromStr(c.Amount)))
		}
		return out.String()
	}
	for _, v := range nibiru.StakingKeeper.GetAllValidators(ctx) {
		op := v.GetOperator()
		got := query[struct {
			Commission  []decCoin `json:"commission"`
			Outstanding []decCoin `json:"outstanding"`
		}](t, nibiru, ctx, addr, fmt.Sprintf(`{"validator_rewards":{"validator":%q}}`, op.String()))
		require.Equal(t, nibiru.DistrKeeper.GetValidatorOutstandingRewards(ctx, op).Rewards.String(), sum(got.Outstanding), op.String())
		require.Equal(t, nibiru.DistrKeeper.GetValidatorAccumulatedCommission(ctx, op).Commission.String(), sum(got.Commission), op.String())

		slashes := query[[]json.RawMessage](t, nibiru, ctx, addr, fmt.Sprintf(`{"validator_slashes":{"validator":%q}}`, op.String()))
		n := 0
		nibiru.DistrKeeper.IterateValidatorSlashEvents(ctx, func(val sdk.ValAddress, _ uint64, _ distrtypes.ValidatorSlashEvent) bool {
			if val.Equals(op) {
				n++
			}
			return false
		})
		require.Len(t, slashes, n, op.String())
	}

	withdraw := query[string](t, nibiru, ctx, addr, fmt.Sprintf(`{"withdraw_address":{"delegator":%q}}`, del.String()))
	require.Equal(t, nibiru.DistrKeeper.GetDelegatorWithdrawAddr(ctx, del).String(), withdraw)
	require.NotEqual(t, del.String(), withdraw, "populate sets a withdraw address")
}

// TestXSlashingReadsMappedRecords: x-slashing (m10) instantiates from the
// authority and params records, then answers params, signing info and missed
// slot queries from the mapped records as the Go keeper does.
// M16_XSLASHING_WASM: cargo build --release --target wasm32-unknown-unknown -p x-slashing
func TestXSlashingReadsMappedRecords(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	ctx, _, _ = populate(t, nibiru, ctx)
	store := ctx.KVStore(nibiru.UnsafeFindStoreKey("slashing"))
	records := map[string][]byte{}
	_, err := mapping.MapSlashing(store, func(k, v []byte) error {
		records[string(k)] = append([]byte{}, v...)
		return nil
	})
	require.NoError(t, err)
	addr := loadContract(t, nibiru, ctx, "M16_XSLASHING_WASM",
		map[string]any{
			"authority": json.RawMessage(records["authority"]), "params": json.RawMessage(records["params"]),
			"signing_infos": []any{}, "evidence": []any{},
		},
		func(out mapping.Sink) error {
			if _, err := mapping.MapSlashing(store, out); err != nil {
				return err
			}
			_, err := mapping.MapEvidence(ctx.KVStore(nibiru.UnsafeFindStoreKey("evidence")), out)
			return err
		})

	got := query[json.RawMessage](t, nibiru, ctx, addr, `{"params":{}}`)
	require.True(t, jsonEqual(got, records["params"]), "%s vs %s", got, records["params"])

	sk := slashing(nibiru)
	type info struct {
		StartHeight         string `json:"start_height"`
		IndexOffset         string `json:"index_offset"`
		JailedUntilNs       string `json:"jailed_until_ns"`
		Tombstoned          bool   `json:"tombstoned"`
		MissedBlocksCounter string `json:"missed_blocks_counter"`
	}
	infos, missedTotal := 0, 0
	sk.IterateValidatorSigningInfos(ctx, func(cons sdk.ConsAddress, want slashingtypes.ValidatorSigningInfo) bool {
		resp := query[struct{ Info info }](t, nibiru, ctx, addr, fmt.Sprintf(`{"signing_info":{"address":%q}}`, cons.String()))
		require.Equal(t, info{
			StartHeight: fmt.Sprint(want.StartHeight), IndexOffset: fmt.Sprint(want.IndexOffset),
			JailedUntilNs: fmt.Sprint(want.JailedUntil.UnixNano()), Tombstoned: want.Tombstoned,
			MissedBlocksCounter: fmt.Sprint(want.MissedBlocksCounter),
		}, resp.Info, cons.String())

		var wantSlots []string
		for _, m := range sk.GetValidatorMissedBlocks(ctx, cons) {
			if m.Missed {
				wantSlots = append(wantSlots, fmt.Sprint(m.Index))
			}
		}
		slots := query[[]string](t, nibiru, ctx, addr, fmt.Sprintf(`{"missed_slots":{"address":%q}}`, cons.String()))
		require.ElementsMatch(t, wantSlots, slots, cons.String())
		infos++
		missedTotal += len(slots)
		return false
	})
	require.Greater(t, infos, 0)
	require.Greater(t, missedTotal, 0, "populate records missed votes")

	// Imported records are the settled form: settle (m1, for genesis import)
	// must leave every one of them as it is.
	_, err = nibiru.WasmKeeper.Sudo(ctx, addr, []byte(`{"settle":{}}`))
	require.NoError(t, err)
	_, err = mapping.MapSlashing(store, func(k, v []byte) error {
		require.Equal(t, string(v), string(nibiru.WasmKeeper.QueryRaw(ctx, addr, k)), "%q", k)
		return nil
	})
	require.NoError(t, err)

	// x-slashing keys evidence by a hash it computes itself; it must be Go's.
	all := query[[]struct {
		Hash     string               `json:"hash"`
		Evidence mapping.Equivocation `json:"evidence"`
	}](t, nibiru, ctx, addr, `{"all_evidence":{}}`)
	want := map[string]mapping.Equivocation{}
	_, err = mapping.MapEvidence(ctx.KVStore(nibiru.UnsafeFindStoreKey("evidence")), func(k, v []byte) error {
		var e mapping.Equivocation
		if err := json.Unmarshal(v, &e); err != nil {
			return err
		}
		want[hex.EncodeToString(k[len(mapping.MapKey("evidence", nil)):])] = e
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, want)
	require.Len(t, all, len(want))
	for _, item := range all {
		require.Equal(t, want[item.Hash], item.Evidence, item.Hash)
	}
}
