package app_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution"
	distrkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// stakingReplica registers x-staking for role x/staking over a copy of the Go
// staking records. x-distribution reads validators and delegations from it.
// The Go staking module keeps running; this test changes no stake after the
// copy. M11_XSTAKING_WASM: an optimized x-staking build.
func stakingReplica(t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context) {
	path := os.Getenv("M11_XSTAKING_WASM")
	if path == "" {
		t.Skip("set M11_XSTAKING_WASM to an optimized x-staking build")
	}
	code, err := os.ReadFile(path)
	require.NoError(t, err)
	gov := wasmkeeper.NewGovPermissionKeeper(&nibiru.WasmKeeper)
	creator := authtypes.NewModuleAddress("x-staking-replica")
	codeID, _, err := gov.Create(ctx, creator, code, &wasmtypes.AccessConfig{Permission: wasmtypes.AccessTypeNobody})
	require.NoError(t, err)
	p := nibiru.StakingKeeper.GetParams(ctx)
	msg, err := json.Marshal(map[string]any{"params": map[string]any{
		"unbonding_time": fmt.Sprint(p.UnbondingTime.Nanoseconds()), "max_validators": p.MaxValidators,
		"max_entries": p.MaxEntries, "historical_entries": p.HistoricalEntries,
		"bond_denom": p.BondDenom, "min_commission_rate": p.MinCommissionRate.String(),
	}})
	require.NoError(t, err)
	addr, _, err := gov.Instantiate(ctx, codeID, creator, nil, msg, "x-staking", nil)
	require.NoError(t, err)
	store := ctx.KVStore(nibiru.UnsafeFindStoreKey(stakingtypes.StoreKey))
	_, err = mapping.MapStaking(store, func(key, value []byte) error {
		if have := nibiru.WasmKeeper.QueryRaw(ctx, addr, key); have != nil {
			var a, b any
			if bytes.Equal(have, value) || (json.Unmarshal(have, &a) == nil &&
				json.Unmarshal(value, &b) == nil && fmt.Sprint(a) == fmt.Sprint(b)) {
				return nil
			}
			return fmt.Errorf("x-staking instantiate wrote %q = %s, mapping has %s", key, have, value)
		}
		return nibiru.WasmKeeper.ImportXContractState(ctx, addr, key, value)
	})
	require.NoError(t, err)
	require.NoError(t, nibiru.WasmKeeper.RegisterXContract(ctx, "x/staking", addr))
}

// TestDistributionContractRoutesWithdrawAndAllocation activates x-distribution
// over the Go records and runs a withdrawal, a block allocation and a second
// withdrawal through keeper/contract.go on the VM. A cache branch taken before
// activation runs the same steps on the Go module; balances, outstanding and
// current rewards and the community pool must match.
func TestDistributionContractRoutesWithdrawAndAllocation(t *testing.T) {
	sum := sha256.Sum256(distribution.ContractWasm())
	require.Equal(t, distribution.ContractWasmSHA256, hex.EncodeToString(sum[:]))
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	ctx = ctx.WithBlockHeight(10)
	k := nibiru.DistrKeeper
	bond := nibiru.StakingKeeper.BondDenom(ctx)
	coin := func(n int64) sdk.Coin { return sdk.NewInt64Coin(bond, n) }

	del := sdk.AccAddress(bytes.Repeat([]byte{7}, 20))
	require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, del, sdk.NewCoins(coin(1_000_000_000))))
	val, found := nibiru.StakingKeeper.GetValidator(ctx, nibiru.StakingKeeper.GetAllValidators(ctx)[0].GetOperator())
	require.True(t, found)
	_, err := stakingkeeper.NewMsgServerImpl(nibiru.StakingKeeper).Delegate(ctx,
		stakingtypes.NewMsgDelegate(del, val.GetOperator(), coin(40_000_000)))
	require.NoError(t, err)
	val, _ = nibiru.StakingKeeper.GetValidator(ctx, val.GetOperator())
	reward := sdk.NewCoins(coin(1_000_003))
	require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, ctx, "distribution", reward))
	k.AllocateTokensToValidator(ctx, val, sdk.NewDecCoinsFromCoins(reward...))
	ctx = ctx.WithBlockHeight(11)

	cons, err := val.GetConsAddr()
	require.NoError(t, err)
	power := val.GetConsensusPower(nibiru.StakingKeeper.PowerReduction(ctx))
	votes := []abci.VoteInfo{{Validator: abci.Validator{Address: cons, Power: power}}}

	type result struct {
		First, Second sdk.Coins
		Balance       sdk.Coins
		Outstanding   sdk.DecCoins
		Current       sdk.DecCoins
		Pool          sdk.DecCoins
	}
	steps := func(ctx sdk.Context) (r result) {
		var err error
		r.First, err = k.WithdrawDelegationRewards(ctx, del, val.GetOperator())
		require.NoError(t, err)
		fees := sdk.NewCoins(coin(500_000))
		require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, ctx, authtypes.FeeCollectorName, fees))
		k.AllocateTokens(ctx, power, votes)
		r.Outstanding = k.GetValidatorOutstandingRewards(ctx, val.GetOperator()).Rewards
		r.Current = k.GetValidatorCurrentRewards(ctx, val.GetOperator()).Rewards
		// m11 does not route GetValidatorCurrentRewards: read the contract's
		// "v" record (map key 0x0001 'v' | operator) instead.
		if addr, ok := nibiru.WasmKeeper.XContract(ctx, distrkeeper.ContractRole); ok {
			var v struct {
				Current sdk.DecCoins `json:"current"`
			}
			key := append([]byte{0, 1, 'v'}, val.GetOperator()...)
			require.NoError(t, json.Unmarshal(nibiru.WasmKeeper.QueryRaw(ctx, addr, key), &v))
			r.Current = v.Current
		}
		r.Pool = k.GetFeePool(ctx).CommunityPool
		r.Second, err = k.WithdrawDelegationRewards(ctx.WithBlockHeight(12), del, val.GetOperator())
		require.NoError(t, err)
		r.Balance = nibiru.BankKeeper.GetAllBalances(ctx, del)
		return r
	}

	nativeCtx, _ := ctx.CacheContext()
	want := steps(nativeCtx)
	require.True(t, want.First.IsAllPositive(), "native withdrawal pays rewards")

	stakingReplica(t, nibiru, ctx)
	require.NoError(t, nibiru.ActivateDistributionContract(ctx))
	addr, active := nibiru.WasmKeeper.XContract(ctx, distrkeeper.ContractRole)
	require.True(t, active)
	require.True(t, nibiru.WasmKeeper.IsPinnedCode(ctx, nibiru.WasmKeeper.GetContractInfo(ctx, addr).CodeID))
	// The Go store is empty: every read below goes to the contract.
	iter := ctx.KVStore(nibiru.UnsafeFindStoreKey("distribution")).Iterator(nil, nil)
	require.False(t, iter.Valid())
	iter.Close()

	require.Equal(t, want, steps(ctx))
}
