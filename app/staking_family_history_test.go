package app_test

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sdkmath "cosmossdk.io/math"
	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	govv1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	tftypes "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
	"github.com/holiman/uint256"
)

// stakingHistory runs committed blocks with votes (val2 misses every third),
// delegations and undelegations, after populate's rewards and redelegation.
func stakingHistory(t *testing.T, nibiru *app.NibiruApp) sdk.Context {
	ctx := testapp.NewContext(nibiru)
	first := tmproto.Header{Height: nibiru.LastBlockHeight() + 1, Time: ctx.BlockTime(), ProposerAddress: ctx.BlockHeader().ProposerAddress}
	nibiru.BeginBlock(sdk.RequestBeginBlock{Header: first})
	ctx = nibiru.NewContext(false, first).WithBlockTime(first.Time)
	sp := nibiru.StakingKeeper.GetParams(ctx)
	sp.UnbondingTime = 40 * time.Second
	require.NoError(t, nibiru.StakingKeeper.SetParams(ctx, sp))
	slashParams := nativeSlashing(nibiru).GetParams(ctx)
	slashParams.SignedBlocksWindow = 20
	slashParams.DowntimeJailDuration = time.Minute
	require.NoError(t, nativeSlashing(nibiru).SetParams(ctx, slashParams))
	populateInBlock = true
	defer func() { populateInBlock = false }()
	ctx, _, val2 := populate(t, nibiru, ctx)

	staking := stakingkeeper.NewMsgServerImpl(nibiru.StakingKeeper)
	_, addrs := testutil.PrivKeyAddressPairs(100)
	v2, _ := nibiru.StakingKeeper.GetValidator(ctx, val2)
	cons2, err := v2.GetConsAddr()
	require.NoError(t, err)
	for h := 0; h < 30; h++ {
		var votes []abci.VoteInfo
		for _, v := range nibiru.StakingKeeper.GetLastValidators(ctx) {
			cons, err := v.GetConsAddr()
			require.NoError(t, err)
			if !nativeSlashing(nibiru).HasValidatorSigningInfo(ctx, cons) {
				continue
			}
			flag := tmproto.BlockIDFlagCommit
			if cons.Equals(cons2) && h%3 == 0 {
				flag = tmproto.BlockIDFlagAbsent
			}
			votes = append(votes, abci.VoteInfo{
				Validator:   abci.Validator{Address: cons, Power: v.GetConsensusPower(nibiru.StakingKeeper.PowerReduction(ctx))},
				BlockIdFlag: flag,
			})
		}
		nibiru.EndBlock(sdk.RequestEndBlock{Height: nibiru.LastBlockHeight() + 1})
		nibiru.Commit()
		header := tmproto.Header{Height: nibiru.LastBlockHeight() + 1, Time: ctx.BlockTime().Add(5 * time.Second)}
		nibiru.BeginBlock(sdk.RequestBeginBlock{Header: header, LastCommitInfo: abci.CommitInfo{Votes: votes}})
		ctx = nibiru.NewContext(false, header).WithBlockTime(header.Time)
		if h < 10 {
			for _, a := range addrs[h*10 : h*10+10] {
				require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, a, sdk.NewCoins(sdk.NewInt64Coin(sp.BondDenom, 10_000_000))))
				_, err := staking.Delegate(ctx, stakingtypes.NewMsgDelegate(a, val2, sdk.NewInt64Coin(sp.BondDenom, 1_000_000)))
				require.NoError(t, err)
				_, err = staking.Undelegate(ctx, stakingtypes.NewMsgUndelegate(a, val2, sdk.NewInt64Coin(sp.BondDenom, 300_000)))
				require.NoError(t, err)
			}
		}
	}
	// Fresh rewards on every validator, so delegators have rewards to compare.
	for i, v := range nibiru.StakingKeeper.GetAllValidators(ctx) {
		reward := sdk.NewCoins(sdk.NewInt64Coin(sp.BondDenom, int64(7_000_003+i)))
		require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, ctx, "distribution", reward))
		nibiru.DistrKeeper.AllocateTokensToValidator(ctx, v, sdk.NewDecCoinsFromCoins(reward...))
	}
	return ctx
}

// recordValues collects the records a stream emits for the given keys.
func recordValues(t *testing.T, ctx sdk.Context, records mapping.RecordsFunc, keys ...string) map[string]json.RawMessage {
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	out := map[string]json.RawMessage{}
	require.NoError(t, records(ctx, func(key, value []byte) error {
		if want[string(key)] {
			out[string(key)] = append(json.RawMessage(nil), value...)
		}
		return nil
	}))
	return out
}

type familyCheck struct {
	failures map[string]string
	checked  map[string]int
	logs     []string
	nonzero  int // delegations with nonzero contract rewards
}

// expect records the first mismatch per contract and counts comparisons.
func (f *familyCheck) expect(contract string, ok bool, format string, args ...any) {
	f.checked[contract]++
	if !ok && f.failures[contract] == "" {
		f.failures[contract] = fmt.Sprintf(format, args...)
	}
}

func (f *familyCheck) query(nibiru *app.NibiruApp, ctx sdk.Context, contract string, addr sdk.AccAddress, msg string, out any) bool {
	bz, err := nibiru.WasmKeeper.QuerySmart(ctx, addr, []byte(msg))
	if err == nil {
		err = json.Unmarshal(bz, out)
	}
	f.expect(contract, err == nil, "query %s: %v", msg, err)
	return err == nil
}

// TestStakingFamilyActivateAll proves D9 for staking, slashing and
// distribution: m16's records go into the m8, m10 and m11 contracts through
// one xcontract.ActivateAll, and each contract then answers like the Go
// keeper. Built contracts are not committed; set M2_XSTAKING_WASM,
// M2_XSLASHING_WASM and M2_XDISTRIBUTION_WASM. M2_RESULTS names a JSON file
// for the per-contract results.
func TestStakingFamilyActivateAll(t *testing.T) {
	code := familyCode(t)
	nibiru, _ := testapp.NewNibiruTestAppPreXConsensus()
	ctx := stakingHistory(t, nibiru)
	staking, slash, distr := stakingFamily(t, nibiru, ctx, code, false)

	check := familyCheck{failures: map[string]string{}, checked: map[string]int{}}
	// Each contract alone first, so one failure does not hide the others.
	for _, c := range []xcontract.Contract[xcontract.None]{staking, slash, distr} {
		cache, _ := ctx.CacheContext()
		start := time.Now()
		err := c.Activate(cache)
		check.expect(c.Label, err == nil, "activate alone: %v", err)
		t.Logf("%s alone: %v in %v", c.Label, err, time.Since(start))
	}
	// Go values come from a branch that never activates: once the app binds
	// the contracts, the Go keepers read the contract store after activation.
	// Each branch is a cache of ctx, so neither sees the other's writes.
	goCtx, _ := ctx.CacheContext()
	ctx, _ = ctx.CacheContext()
	start := time.Now()
	errAll := xcontract.ActivateAll(ctx, staking, slash, distr)
	t.Logf("ActivateAll: %v in %v", errAll, time.Since(start))

	if errAll == nil {
		addr := func(c xcontract.Contract[xcontract.None]) sdk.AccAddress { a, _ := c.Addr(ctx); return a }
		compareStaking(t, &check, nibiru, goCtx, ctx, addr(staking))
		compareSlashing(&check, nibiru, goCtx, ctx, addr(slash))
		compareDistribution(&check, nibiru, goCtx, ctx, addr(distr))
	}

	results := map[string]any{"activate_all": fmt.Sprint(errAll), "failures": check.failures, "checked": check.checked,
		"values": check.logs, "nonzero_delegation_rewards": check.nonzero}
	if path := os.Getenv("M2_RESULTS"); path != "" {
		bz, err := json.MarshalIndent(results, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, bz, 0o644))
	}
	t.Logf("results: %+v", results)
	require.NoError(t, errAll)
	require.Empty(t, check.failures)
	require.Positive(t, check.nonzero, "rewards must be nonzero for the comparison to mean anything")

	// Negative control: a Go value changed after activation must be caught.
	vals := nibiru.StakingKeeper.GetAllValidators(goCtx)
	v := vals[len(vals)-1]
	v.Tokens = v.Tokens.AddRaw(1)
	nibiru.StakingKeeper.SetValidator(goCtx, v)
	control := familyCheck{failures: map[string]string{}, checked: map[string]int{}}
	stakingAddr, _ := staking.Addr(ctx)
	compareStaking(t, &control, nibiru, goCtx, ctx, stakingAddr)
	require.Contains(t, control.failures["x-staking"], "tokens")
}

// familyCode reads the built contracts named by M2_XSTAKING_WASM,
// M2_XSLASHING_WASM and M2_XDISTRIBUTION_WASM, or skips the test.
func familyCode(t *testing.T) map[string][]byte {
	code := map[string][]byte{}
	for _, env := range []string{"M2_XSTAKING_WASM", "M2_XSLASHING_WASM", "M2_XDISTRIBUTION_WASM"} {
		path := os.Getenv(env)
		if path == "" {
			t.Skipf("set %s to a built contract", env)
		}
		bz, err := os.ReadFile(path)
		require.NoError(t, err)
		code[env] = bz
	}
	return code
}

// stakingFamily describes the three contracts as an upgrade would activate
// them from m16's records. With deleteLegacy, activation deletes every Go
// record m16's inventory does not keep in the host store.
func stakingFamily(t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context, code map[string][]byte, deleteLegacy bool) (staking, slash, distr xcontract.Contract[xcontract.None]) {
	key := nibiru.UnsafeFindStoreKey
	sp := nibiru.StakingKeeper.GetParams(ctx)

	stakingRecords := mapping.StakingRecords(key("staking"))
	slashingRecords := mapping.SlashingRecords(key("slashing"))
	distrRecords := mapping.DistributionRecords(key("distribution"), sp.BondDenom)
	contract := func(name, env string, records mapping.RecordsFunc, instantiate func(sdk.Context) (map[string]any, error)) xcontract.Contract[xcontract.None] {
		c := xcontract.Contract[xcontract.None]{
			Wasm: &nibiru.WasmKeeper, Role: "x/" + name, Label: "x-" + name,
			Creator: authtypes.NewModuleAddress("x-" + name + "-m2test"),
			Code:    code[env], Store: key(name), Records: records, Instantiate: instantiate,
		}
		if deleteLegacy {
			c.LegacyKeys, c.LegacyPrefixes = legacyStores(name)
		}
		return c
	}
	staking = contract("staking", "M2_XSTAKING_WASM", stakingRecords, func(sdk.Context) (map[string]any, error) {
		return map[string]any{"params": map[string]any{
			"unbonding_time": fmt.Sprint(sp.UnbondingTime.Nanoseconds()), "max_validators": sp.MaxValidators,
			"max_entries": sp.MaxEntries, "historical_entries": sp.HistoricalEntries,
			"bond_denom": sp.BondDenom, "min_commission_rate": sp.MinCommissionRate.String(),
		}}, nil
	})
	slash = contract("slashing", "M2_XSLASHING_WASM", slashingRecords, func(ctx sdk.Context) (map[string]any, error) {
		rec := recordValues(t, ctx, slashingRecords, "authority", "params")
		var authority string
		if err := json.Unmarshal(rec["authority"], &authority); err != nil {
			return nil, err
		}
		return map[string]any{"authority": authority, "params": rec["params"], "signing_infos": []any{}, "evidence": []any{}}, nil
	})
	distr = contract("distribution", "M2_XDISTRIBUTION_WASM", distrRecords, func(ctx sdk.Context) (map[string]any, error) {
		rec := recordValues(t, ctx, distrRecords, "config", "params", "pool")
		return map[string]any{"config": rec["config"], "params": rec["params"], "community_pool": rec["pool"]}, nil
	})
	return staking, slash, distr
}

// legacyStores lists the Go keys and prefixes of one module that activation
// deletes: all but the prefixes m16's inventory marks Keep.
func legacyStores(module string) (keys, prefixes [][]byte) {
	for _, p := range mapping.Inventory()[module] {
		switch {
		case p.Action == mapping.Keep:
		case p.Exact:
			keys = append(keys, p.Key)
		default:
			prefixes = append(prefixes, p.Key)
		}
	}
	return keys, prefixes
}

func compareStaking(t *testing.T, f *familyCheck, nibiru *app.NibiruApp, ctx, wasmCtx sdk.Context, addr sdk.AccAddress) {
	const c = "x-staking"
	type validator struct {
		Tokens          string   `json:"tokens"`
		DelegatorShares string   `json:"delegator_shares"`
		Jailed          bool     `json:"jailed"`
		Status          string   `json:"status"`
		UnbondingIDs    []uint64 `json:"unbonding_ids"`
	}
	vals := nibiru.StakingKeeper.GetAllValidators(ctx)
	for _, v := range vals {
		var got *validator
		if !f.query(nibiru, wasmCtx, c, addr, fmt.Sprintf(`{"validator":{"operator":%q}}`, v.OperatorAddress), &got) {
			continue
		}
		f.expect(c, got != nil, "validator %s missing", v.OperatorAddress)
		if got == nil {
			continue
		}
		f.expect(c, got.Tokens == v.Tokens.String(), "validator %s tokens %s, Go %s", v.OperatorAddress, got.Tokens, v.Tokens)
		shares, err := sdk.NewDecFromStr(got.DelegatorShares)
		f.expect(c, err == nil && shares.Equal(v.DelegatorShares), "validator %s shares %s, Go %s", v.OperatorAddress, got.DelegatorShares, v.DelegatorShares)
		f.expect(c, got.Jailed == v.Jailed, "validator %s jailed %v, Go %v", v.OperatorAddress, got.Jailed, v.Jailed)
		f.expect(c, strings.EqualFold(strings.TrimPrefix(v.Status.String(), "BOND_STATUS_"), strings.ReplaceAll(got.Status, "_", "")) ||
			strings.EqualFold(v.Status.String(), got.Status), "validator %s status %s, Go %s", v.OperatorAddress, got.Status, v.Status)
		f.expect(c, len(got.UnbondingIDs) == len(v.UnbondingIds), "validator %s unbonding ids %v, Go %v", v.OperatorAddress, got.UnbondingIDs, v.UnbondingIds)
	}
	type delegation struct {
		Shares string `json:"shares"`
	}
	for _, d := range nibiru.StakingKeeper.GetAllDelegations(ctx) {
		var got *delegation
		msg := fmt.Sprintf(`{"delegation":{"delegator":%q,"validator":%q}}`, d.DelegatorAddress, d.ValidatorAddress)
		if !f.query(nibiru, wasmCtx, c, addr, msg, &got) {
			continue
		}
		ok := got != nil
		if ok {
			shares, err := sdk.NewDecFromStr(got.Shares)
			ok = err == nil && shares.Equal(d.Shares)
		}
		f.expect(c, ok, "delegation %s/%s: contract %+v, Go %s", d.DelegatorAddress, d.ValidatorAddress, got, d.Shares)
	}
	var last []validator
	if f.query(nibiru, wasmCtx, c, addr, `{"last_validators":{}}`, &last) {
		f.expect(c, len(last) == len(nibiru.StakingKeeper.GetLastValidators(ctx)), "last validators %d, Go %d", len(last), len(nibiru.StakingKeeper.GetLastValidators(ctx)))
	}
	require.Positive(t, f.checked[c])
}

func compareSlashing(f *familyCheck, nibiru *app.NibiruApp, ctx, wasmCtx sdk.Context, addr sdk.AccAddress) {
	const c = "x-slashing"
	type info struct {
		StartHeight         string `json:"start_height"`
		IndexOffset         string `json:"index_offset"`
		JailedUntilNs       string `json:"jailed_until_ns"`
		Tombstoned          bool   `json:"tombstoned"`
		MissedBlocksCounter string `json:"missed_blocks_counter"`
	}
	type response struct {
		Info info `json:"info"`
	}
	n := 0
	nativeSlashing(nibiru).IterateValidatorSigningInfos(ctx, func(cons sdk.ConsAddress, want slashingtypes.ValidatorSigningInfo) bool {
		n++
		var got response
		if !f.query(nibiru, wasmCtx, c, addr, fmt.Sprintf(`{"signing_info":{"address":%q}}`, cons.String()), &got) {
			return false
		}
		f.logs = append(f.logs, fmt.Sprintf("slashing %s: contract %+v, Go missed %d offset %d", cons, got.Info, want.MissedBlocksCounter, want.IndexOffset))
		f.expect(c, got.Info.MissedBlocksCounter == fmt.Sprint(want.MissedBlocksCounter),
			"%s missed counter %s, Go %d", cons, got.Info.MissedBlocksCounter, want.MissedBlocksCounter)
		f.expect(c, got.Info.IndexOffset == fmt.Sprint(want.IndexOffset), "%s index offset %s, Go %d", cons, got.Info.IndexOffset, want.IndexOffset)
		f.expect(c, got.Info.StartHeight == fmt.Sprint(want.StartHeight), "%s start height %s, Go %d", cons, got.Info.StartHeight, want.StartHeight)
		f.expect(c, got.Info.Tombstoned == want.Tombstoned, "%s tombstoned %v, Go %v", cons, got.Info.Tombstoned, want.Tombstoned)
		f.expect(c, got.Info.JailedUntilNs == fmt.Sprint(want.JailedUntil.UnixNano()), "%s jailed until %s, Go %d", cons, got.Info.JailedUntilNs, want.JailedUntil.UnixNano())
		var slots []string
		if f.query(nibiru, wasmCtx, c, addr, fmt.Sprintf(`{"missed_slots":{"address":%q}}`, cons.String()), &slots) {
			f.expect(c, fmt.Sprint(len(slots)) == fmt.Sprint(want.MissedBlocksCounter), "%s missed slots %d, Go counter %d", cons, len(slots), want.MissedBlocksCounter)
		}
		return false
	})
	f.expect(c, n > 0, "no Go signing infos to compare")
}

func compareDistribution(f *familyCheck, nibiru *app.NibiruApp, ctx, wasmCtx sdk.Context, addr sdk.AccAddress) {
	const c = "x-distribution"
	type rewards struct {
		Period      uint64       `json:"period"`
		Current     sdk.DecCoins `json:"current"`
		Commission  sdk.DecCoins `json:"commission"`
		Outstanding sdk.DecCoins `json:"outstanding"`
	}
	same := func(a, b sdk.DecCoins) bool { return a.IsEqual(b) || (a.IsZero() && b.IsZero()) }
	for _, v := range nibiru.StakingKeeper.GetAllValidators(ctx) {
		op := v.GetOperator()
		var got rewards
		if !f.query(nibiru, wasmCtx, c, addr, fmt.Sprintf(`{"validator_rewards":{"validator":%q}}`, op.String()), &got) {
			continue
		}
		out := nibiru.DistrKeeper.GetValidatorOutstandingRewards(ctx, op).Rewards
		com := nibiru.DistrKeeper.GetValidatorAccumulatedCommission(ctx, op).Commission
		cur := nibiru.DistrKeeper.GetValidatorCurrentRewards(ctx, op)
		f.logs = append(f.logs, fmt.Sprintf("distribution %s: outstanding %s commission %s current %s period %d", op, got.Outstanding, got.Commission, got.Current, got.Period))
		f.expect(c, same(got.Outstanding, out), "%s outstanding %s, Go %s", op, got.Outstanding, out)
		f.expect(c, same(got.Commission, com), "%s commission %s, Go %s", op, got.Commission, com)
		f.expect(c, same(got.Current, cur.Rewards) && got.Period == cur.Period, "%s current %s period %d, Go %s period %d", op, got.Current, got.Period, cur.Rewards, cur.Period)
	}
	var pool sdk.DecCoins
	if f.query(nibiru, wasmCtx, c, addr, `{"community_pool":{}}`, &pool) {
		want := nibiru.DistrKeeper.GetFeePool(ctx).CommunityPool
		f.expect(c, same(pool, want), "community pool %s, Go %s", pool, want)
	}
	for _, d := range nibiru.StakingKeeper.GetAllDelegations(ctx) {
		var got sdk.DecCoins
		msg := fmt.Sprintf(`{"delegation_rewards":{"delegator":%q,"validator":%q}}`, d.DelegatorAddress, d.ValidatorAddress)
		if !f.query(nibiru, wasmCtx, c, addr, msg, &got) {
			break
		}
		val := nibiru.StakingKeeper.Validator(ctx, d.GetValidatorAddr())
		cache, _ := ctx.CacheContext()
		endingPeriod := nibiru.DistrKeeper.IncrementValidatorPeriod(cache, val)
		want := nibiru.DistrKeeper.CalculateDelegationRewards(cache, val, d, endingPeriod)
		if !got.IsZero() {
			f.nonzero++
		}
		f.expect(c, same(got, want), "delegation rewards %s/%s %s, Go %s", d.DelegatorAddress, d.ValidatorAddress, got, want)
	}
}

// Fixture from m16's x/wasm/xcontract/mapping/mapping_test.go (0e836df12).
func nativeSlashing(nibiru *app.NibiruApp) slashingkeeper.Keeper {
	return slashingkeeper.NewKeeper(nibiru.AppCodec(), nibiru.LegacyAmino(),
		nibiru.UnsafeFindStoreKey("slashing"), nibiru.StakingKeeper,
		authtypes.NewModuleAddress("gov").String())
}

func stores(nibiru *app.NibiruApp, ctx sdk.Context) mapping.Stores {
	kv := func(name string) storetypes.KVStore { return ctx.KVStore(nibiru.UnsafeFindStoreKey(name)) }
	return mapping.Stores{
		Bank: kv("bank"), Staking: kv("staking"), Slashing: kv("slashing"),
		Distribution: kv("distribution"), Gov: kv("gov"), TokenFactory: kv("tokenfactory"),
		EVM: kv("evm"), Evidence: kv("evidence"),
	}
}

// populate drives the real keepers through the state shapes the mapping
// must handle and returns the delegator used.
func populate(t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context) (sdk.Context, sdk.AccAddress, sdk.ValAddress) {
	_, addrs := testutil.PrivKeyAddressPairs(3)
	del, op2, voter := addrs[0], addrs[1], addrs[2]
	bond := nibiru.StakingKeeper.BondDenom(ctx)
	funds := sdk.NewCoins(sdk.NewInt64Coin(bond, 1_000_000_000_000))
	for _, a := range addrs {
		require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, a, funds))
	}
	vals := nibiru.StakingKeeper.GetAllValidators(ctx)
	require.NotEmpty(t, vals)
	val1 := vals[0].GetOperator()

	staking := stakingkeeper.NewMsgServerImpl(nibiru.StakingKeeper)
	val2 := sdk.ValAddress(op2)
	create, err := stakingtypes.NewMsgCreateValidator(val2, ed25519.GenPrivKey().PubKey(),
		sdk.NewInt64Coin(bond, 50_000_000_000), stakingtypes.Description{Moniker: "second"},
		stakingtypes.NewCommissionRates(sdkmath.LegacyNewDecWithPrec(1, 1),
			sdkmath.LegacyNewDecWithPrec(2, 1), sdkmath.LegacyNewDecWithPrec(1, 2)),
		sdkmath.OneInt())
	require.NoError(t, err)
	_, err = staking.CreateValidator(ctx, create)
	require.NoError(t, err)
	nibiru.StakingKeeper.BlockValidatorUpdates(ctx)

	amt := func(n int64) sdk.Coin { return sdk.NewInt64Coin(bond, n) }
	_, err = staking.Delegate(ctx, stakingtypes.NewMsgDelegate(del, val1, amt(30_000_000)))
	require.NoError(t, err)
	_, err = staking.Delegate(ctx, stakingtypes.NewMsgDelegate(del, val2, amt(20_000_000)))
	require.NoError(t, err)
	_, err = staking.Undelegate(ctx, stakingtypes.NewMsgUndelegate(del, val1, amt(5_000_000)))
	require.NoError(t, err)
	_, err = staking.BeginRedelegate(ctx, stakingtypes.NewMsgBeginRedelegate(del, val1, val2, amt(7_000_000)))
	require.NoError(t, err)
	nibiru.StakingKeeper.BlockValidatorUpdates(ctx)

	// Rewards: fund the distribution account, then allocate the same amount.
	reward := sdk.NewCoins(amt(1_000_003))
	require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, ctx, "distribution", reward))
	v2, found := nibiru.StakingKeeper.GetValidator(ctx, val2)
	require.True(t, found)
	nibiru.DistrKeeper.AllocateTokensToValidator(ctx, v2, sdk.NewDecCoinsFromCoins(reward...))
	require.NoError(t, nibiru.DistrKeeper.SetWithdrawAddr(ctx, del, voter))

	// Missed blocks for the second validator.
	cons, err := v2.GetConsAddr()
	require.NoError(t, err)
	for h := int64(2); h < 6; h++ {
		ctx = ctx.WithBlockHeight(h)
		nativeSlashing(nibiru).HandleValidatorSignature(ctx, cons.Bytes(), 10, h%2 == 0)
	}

	// Gov: one proposal in voting with a vote, one collecting deposits.
	p1, err := nibiru.GovKeeper.SubmitProposal(ctx, nil, "", "one", "first", del)
	require.NoError(t, err)
	min := nibiru.GovKeeper.GetParams(ctx).MinDeposit
	_, err = nibiru.GovKeeper.AddDeposit(ctx, p1.Id, del, min)
	require.NoError(t, err)
	require.NoError(t, nibiru.GovKeeper.AddVote(ctx, p1.Id, voter, govv1.NewNonSplitVoteOption(govv1.OptionYes), ""))
	p2, err := nibiru.GovKeeper.SubmitProposal(ctx, nil, "", "two", "second", voter)
	require.NoError(t, err)
	_, err = nibiru.GovKeeper.AddDeposit(ctx, p2.Id, voter, sdk.NewCoins(amt(1)))
	require.NoError(t, err)

	// Tokenfactory denom, minted so it has a supply.
	_, err = nibiru.TokenFactoryKeeper.CreateDenom(ctx, &tftypes.MsgCreateDenom{Sender: mapping.GovModuleAddr.String(), Subdenom: "apple"})
	require.NoError(t, err)

	// Handled double-sign evidence, stored as the evidence keeper's
	// SetEvidence stores it.
	equivocator, ok := nibiru.StakingKeeper.GetValidator(ctx, val2)
	require.True(t, ok)
	evCons, err := equivocator.GetConsAddr()
	require.NoError(t, err)
	ev := &evidencetypes.Equivocation{Height: 3, Time: ctx.BlockTime(), Power: 10, ConsensusAddress: evCons.String()}
	bz, err := nibiru.AppCodec().MarshalInterface(ev)
	require.NoError(t, err)
	ctx.KVStore(nibiru.UnsafeFindStoreKey("evidence")).Set(append([]byte{0x00}, ev.Hash()...), bz)

	// A wei remainder on the delegator.
	nibiru.BankKeeper.AddWei(ctx, del, uint256.NewInt(123))
	// The EVM's EndBlock commits the block's wei delta to NetWeiBlockDelta.
	// Inside a real block (stakingHistory), the app's EndBlock does it.
	if !populateInBlock {
		nibiru.EvmKeeper.EndBlock(ctx, sdk.RequestEndBlock{})
	}
	return ctx, del, val2
}

// populateInBlock is set by callers that end the block through the app.
var populateInBlock bool
