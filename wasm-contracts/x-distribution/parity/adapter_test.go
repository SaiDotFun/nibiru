package parity

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"sort"
	"strconv"
	"testing"

	sdkerrors "cosmossdk.io/errors"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	moduletestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module/testutil"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

var stakingWasm = flag.String("staking", "", "optimized x-staking build, for the adapter test")

const denom = "unibi"

// cdc writes an empty list and a missing one alike, as clients see them.
var cdc = moduletestutil.MakeTestEncodingConfig(distribution.AppModuleBasic{}).Codec

// TestAdapterMatchesModule branches one app state, activates the contracts on
// one branch, and compares every keeper operation between the two.
func TestAdapterMatchesModule(t *testing.T) {
	sum := sha256.Sum256(distribution.ContractWasm())
	require.Equal(t, distribution.ContractWasmSHA256, hex.EncodeToString(sum[:]))
	if *stakingWasm == "" {
		t.Skip("needs -args -staking=FILE, an optimized x-staking build")
	}
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	k, sk := nibiru.DistrKeeper, nibiru.StakingKeeper
	exec := wasmkeeper.NewDefaultPermissionKeeper(nibiru.WasmKeeper)
	k.BindWasm(nibiru.WasmKeeper, exec)
	nibiru.WasmMsgHandlerArgs.XQueries[keeper.ContractRole] = k.HostQuery

	fund := func(ctx sdk.Context, amount int64) {
		require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, ctx, authtypes.FeeCollectorName, sdk.NewCoins(
			sdk.NewInt64Coin(denom, amount), sdk.NewInt64Coin("tf/nibi1abc/usdx", amount/7+1))))
	}
	votes := func(ctx sdk.Context) (votes []abci.VoteInfo, total int64) {
		for i, val := range sk.GetAllValidators(ctx) {
			cons, err := val.GetConsAddr()
			require.NoError(t, err)
			power := int64(10 + 3*i)
			total += power
			votes = append(votes, abci.VoteInfo{Validator: abci.Validator{Address: cons, Power: power}})
		}
		return votes, total
	}
	begin := func(ctx sdk.Context, fees int64) (any, error) {
		fund(ctx, fees)
		list, total := votes(ctx)
		k.AllocateTokens(ctx, total, list)
		return nil, nil
	}

	// Build native state: rewards, a second delegator, a slash, an account
	// with a withdraw address.
	val := sk.GetAllValidators(ctx)[0]
	op := val.GetOperator()
	owner := sdk.AccAddress(op)
	alice, bob := testutil.NewAccAddress(), testutil.NewAccAddress()
	for _, a := range []sdk.AccAddress{alice, bob} {
		require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, a, sdk.NewCoins(sdk.NewInt64Coin(denom, 1e12))))
	}
	next := func() { ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1) }
	delegate := func(d sdk.AccAddress, amount int64) {
		val, _ := sk.GetValidator(ctx, op)
		_, err := sk.Delegate(ctx, d, sdk.NewInt(amount), stakingtypes.Unbonded, val, true)
		require.NoError(t, err)
	}
	val.Commission.Rate = sdk.NewDecWithPrec(7, 2)
	sk.SetValidator(ctx, val)
	delegate(alice, 1_234_567)
	next()
	_, _ = begin(ctx, 1_000_003)
	cons, err := val.GetConsAddr()
	require.NoError(t, err)
	power := val.GetConsensusPower(sk.PowerReduction(ctx))
	sk.Slash(ctx, cons, ctx.BlockHeight(), power, sdk.NewDecWithPrec(13, 3))
	next()
	delegate(bob, 7_654_321)
	require.NoError(t, k.SetWithdrawAddr(ctx, bob, alice))
	next()
	_, _ = begin(ctx, 999_983)
	next()

	native, _ := ctx.CacheContext()
	contract, _ := ctx.CacheContext()
	installStaking(t, nibiru, contract)
	require.NoError(t, nibiru.ActivateDistributionContract(contract))
	left := contract.KVStore(nibiru.UnsafeFindStoreKey(types.StoreKey)).Iterator(nil, nil)
	require.False(t, left.Valid(), "the Go store must be empty after activation")
	require.NoError(t, left.Close())

	stake := func(ctx sdk.Context) obj {
		v, _ := sk.GetValidator(ctx, op)
		return obj{"operator": op.String(), "tokens": v.Tokens, "delegator_shares": v.DelegatorShares}
	}
	// hook runs the Go hook on one branch and staking's message on the other.
	hook := func(name string, fields func(sdk.Context) obj, run func(sdk.Context) error) func(sdk.Context) (any, error) {
		return func(ctx sdk.Context) (any, error) {
			if _, active := nibiru.WasmKeeper.XContract(ctx, keeper.ContractRole); !active {
				return nil, run(ctx)
			}
			bz, err := json.Marshal(obj{name: fields(ctx)})
			require.NoError(t, err)
			require.Error(t, run(ctx), "Go staking must not write rewards that the contract owns")
			return nil, k.RunContractHook(ctx, bz)
		}
	}
	delegation := func(d sdk.AccAddress) func(sdk.Context) obj {
		return func(ctx sdk.Context) obj {
			del, _ := sk.GetDelegation(ctx, d, op)
			return obj{"delegator": d.String(), "validator": stake(ctx), "shares": del.Shares}
		}
	}
	srv, q := keeper.NewMsgServerImpl(k), keeper.NewQuerier(k)
	gov := authtypes.NewModuleAddress("gov").String()
	distr := authtypes.NewModuleAddress(types.ModuleName)
	stranger := sdk.ValAddress(testutil.NewAccAddress())
	coins := sdk.NewCoins(sdk.NewInt64Coin(denom, 1234))

	type op_ struct {
		name string
		run  func(ctx sdk.Context) (any, error)
	}
	ops := []op_{
		{"withdraw", func(ctx sdk.Context) (any, error) { return k.WithdrawDelegationRewards(ctx, alice, op) }},
		{"withdraw to other address", func(ctx sdk.Context) (any, error) { return k.WithdrawDelegationRewards(ctx, bob, op) }},
		{"withdraw nothing", func(ctx sdk.Context) (any, error) { return k.WithdrawDelegationRewards(ctx, alice, op) }},
		{"withdraw without delegation", func(ctx sdk.Context) (any, error) { return k.WithdrawDelegationRewards(ctx, distr, op) }},
		{"withdraw from no validator", func(ctx sdk.Context) (any, error) { return k.WithdrawDelegationRewards(ctx, alice, stranger) }},
		{"commission", func(ctx sdk.Context) (any, error) { return k.WithdrawValidatorCommission(ctx, op) }},
		{"commission of no validator", func(ctx sdk.Context) (any, error) { return k.WithdrawValidatorCommission(ctx, stranger) }},
		{"begin block", func(ctx sdk.Context) (any, error) { return begin(ctx, 31_415_926) }},
		{"zero commission begin block", func(ctx sdk.Context) (any, error) { return begin(ctx, 1) }},
		{"set withdraw address", func(ctx sdk.Context) (any, error) { return nil, k.SetWithdrawAddr(ctx, alice, bob) }},
		{"set blocked withdraw address", func(ctx sdk.Context) (any, error) { return nil, k.SetWithdrawAddr(ctx, alice, distr) }},
		{"fund pool", func(ctx sdk.Context) (any, error) { return nil, k.FundCommunityPool(ctx, coins, alice) }},
		{"spend pool", func(ctx sdk.Context) (any, error) {
			return srv.CommunityPoolSpend(ctx, &types.MsgCommunityPoolSpend{Authority: gov, Recipient: bob.String(), Amount: coins})
		}},
		{"spend too much", func(ctx sdk.Context) (any, error) {
			return srv.CommunityPoolSpend(ctx, &types.MsgCommunityPoolSpend{
				Authority: gov, Recipient: bob.String(), Amount: sdk.NewCoins(sdk.NewInt64Coin(denom, 1e15)),
			})
		}},
		{"before shares modified", hook("before_delegation_shares_modified", delegation(alice), func(ctx sdk.Context) error {
			return k.Hooks().BeforeDelegationSharesModified(ctx, alice, op)
		})},
		{"after modified", hook("after_delegation_modified", delegation(alice), func(ctx sdk.Context) error {
			return k.Hooks().AfterDelegationModified(ctx, alice, op)
		})},
		{"both hooks in one call", func(ctx sdk.Context) (any, error) {
			if _, active := nibiru.WasmKeeper.XContract(ctx, keeper.ContractRole); active {
				fields := delegation(bob)(ctx)
				before, err := json.Marshal(obj{"before_delegation_shares_modified": fields})
				require.NoError(t, err)
				after, err := json.Marshal(obj{"after_delegation_modified": fields})
				require.NoError(t, err)
				return nil, k.RunContractHooks(ctx, []json.RawMessage{before, after})
			}
			if err := k.Hooks().BeforeDelegationSharesModified(ctx, bob, op); err != nil {
				return nil, err
			}
			return nil, k.Hooks().AfterDelegationModified(ctx, bob, op)
		}},
		{"slash", hook("before_validator_slashed", func(ctx sdk.Context) obj {
			return obj{"validator": stake(ctx), "fraction": sdk.ZeroDec()}
		}, func(ctx sdk.Context) error { return k.Hooks().BeforeValidatorSlashed(ctx, op, sdk.ZeroDec()) })},
		{"begin block after slash", func(ctx sdk.Context) (any, error) { return begin(ctx, 27_182_818) }},
		{"disable withdraw addresses", func(ctx sdk.Context) (any, error) {
			p := types.DefaultParams()
			p.CommunityTax, p.WithdrawAddrEnabled = sdk.NewDecWithPrec(5, 2), false
			return srv.UpdateParams(ctx, &types.MsgUpdateParams{Authority: gov, Params: p})
		}},
		{"set disabled withdraw address", func(ctx sdk.Context) (any, error) { return nil, k.SetWithdrawAddr(ctx, bob, bob) }},
		{"withdraw after slash", func(ctx sdk.Context) (any, error) { return k.WithdrawDelegationRewards(ctx, owner, op) }},
		{"query current rewards", func(ctx sdk.Context) (any, error) {
			r := k.GetValidatorCurrentRewards(ctx, op)
			return &r, nil
		}},
		{"query params", func(ctx sdk.Context) (any, error) { return q.Params(ctx, &types.QueryParamsRequest{}) }},
		{"query pool", func(ctx sdk.Context) (any, error) { return q.CommunityPool(ctx, &types.QueryCommunityPoolRequest{}) }},
		{"query info", func(ctx sdk.Context) (any, error) {
			return q.ValidatorDistributionInfo(ctx, &types.QueryValidatorDistributionInfoRequest{ValidatorAddress: op.String()})
		}},
		{"query outstanding", func(ctx sdk.Context) (any, error) {
			return q.ValidatorOutstandingRewards(ctx, &types.QueryValidatorOutstandingRewardsRequest{ValidatorAddress: op.String()})
		}},
		{"query commission", func(ctx sdk.Context) (any, error) {
			return q.ValidatorCommission(ctx, &types.QueryValidatorCommissionRequest{ValidatorAddress: op.String()})
		}},
		{"query slashes", func(ctx sdk.Context) (any, error) {
			return q.ValidatorSlashes(ctx, &types.QueryValidatorSlashesRequest{ValidatorAddress: op.String(), EndingHeight: 1000})
		}},
		{"query rewards", func(ctx sdk.Context) (any, error) {
			return q.DelegationRewards(ctx, &types.QueryDelegationRewardsRequest{DelegatorAddress: bob.String(), ValidatorAddress: op.String()})
		}},
		{"query total rewards", func(ctx sdk.Context) (any, error) {
			return q.DelegationTotalRewards(ctx, &types.QueryDelegationTotalRewardsRequest{DelegatorAddress: bob.String()})
		}},
		{"query withdraw address", func(ctx sdk.Context) (any, error) {
			return q.DelegatorWithdrawAddress(ctx, &types.QueryDelegatorWithdrawAddressRequest{DelegatorAddress: alice.String()})
		}},
	}

	outcome := func(ctx sdk.Context, op op_) string {
		cache, commit := ctx.WithEventManager(sdk.NewEventManager()).CacheContext()
		data, err := op.run(cache)
		if msg, ok := data.(codec.ProtoMarshaler); ok && err == nil {
			data = json.RawMessage(cdc.MustMarshalJSON(msg))
		}
		result := obj{"data": data}
		if err != nil {
			space, code, _ := sdkerrors.ABCIInfo(err, false)
			result = obj{"error": space + strconv.Itoa(int(code))}
		} else {
			// The gRPC queries of the Go module write to their own context.
			if op.name[:5] != "query" {
				commit()
			}
			events := []string{}
			for _, e := range cache.EventManager().Events() {
				line := e.Type
				for _, a := range e.Attributes {
					line += " " + a.Key + "=" + a.Value
				}
				events = append(events, line)
			}
			result["events"] = events
		}
		result["balance"] = nibiru.BankKeeper.GetAllBalances(ctx, distr).String()
		result["genesis"] = genesis(k, ctx)
		bz, err := json.MarshalIndent(result, "", " ")
		require.NoError(t, err)
		return string(bz)
	}
	require.Equal(t, string(genesis(k, native)), string(genesis(k, contract)), "state after activation")
	for _, op := range ops {
		native = native.WithBlockHeight(native.BlockHeight() + 1)
		contract = contract.WithBlockHeight(contract.BlockHeight() + 1)
		require.Equal(t, outcome(native, op), outcome(contract, op), op.name)
	}
}

// genesis exports the module without what the contract does not keep, in an
// order that does not depend on the store.
func genesis(k keeper.Keeper, ctx sdk.Context) json.RawMessage {
	gs := k.ExportGenesis(ctx)
	gs.PreviousProposer = ""
	sort.Slice(gs.ValidatorHistoricalRewards, func(i, j int) bool {
		a, b := gs.ValidatorHistoricalRewards[i], gs.ValidatorHistoricalRewards[j]
		return a.ValidatorAddress < b.ValidatorAddress || a.ValidatorAddress == b.ValidatorAddress && a.Period < b.Period
	})
	return cdc.MustMarshalJSON(gs)
}

// installStaking registers an x-staking contract holding a copy of the Go
// staking state. It answers queries only.
func installStaking(t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context) {
	code, err := os.ReadFile(*stakingWasm)
	require.NoError(t, err)
	wasm, creator := nibiru.WasmKeeper, authtypes.NewModuleAddress("x-staking-adapter")
	host := wasmkeeper.NewGovPermissionKeeper(wasm)
	id, _, err := host.Create(ctx, creator, code, &wasmtypes.AccessConfig{Permission: wasmtypes.AccessTypeNobody})
	require.NoError(t, err)
	p := nibiru.StakingKeeper.GetParams(ctx)
	msg, err := json.Marshal(obj{"params": obj{
		"unbonding_time": strconv.FormatInt(int64(p.UnbondingTime), 10), "max_validators": p.MaxValidators,
		"max_entries": p.MaxEntries, "historical_entries": p.HistoricalEntries,
		"bond_denom": p.BondDenom, "min_commission_rate": p.MinCommissionRate,
	}})
	require.NoError(t, err)
	addr, _, err := host.Instantiate(ctx, id, creator, nil, msg, "x-staking", nil)
	require.NoError(t, err)
	store := ctx.KVStore(nibiru.UnsafeFindStoreKey(stakingtypes.StoreKey))
	_, err = mapping.MapStaking(store, func(key, value []byte) error {
		if key[0] == stakingtypes.ParamsKey[0] {
			return nil // written by the instantiation
		}
		return wasm.ImportXContractState(ctx, addr, key, value)
	})
	require.NoError(t, err)
	require.NoError(t, wasm.RegisterXContract(ctx, "x/staking", addr))
}
