package mapping_test

import (
	"crypto/sha256"
	"encoding/json"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	govv1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	tftypes "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

type record struct {
	module     string
	key, value []byte
}

// collect returns a sink factory that appends every record in order.
func collect(out *[]record) func(string) mapping.Sink {
	return func(module string) mapping.Sink {
		return func(key, value []byte) error {
			*out = append(*out, record{module, append([]byte{}, key...), append([]byte{}, value...)})
			return nil
		}
	}
}

// slashing builds a slashing keeper on the app's store; the app keeps its
// own keeper unexported.
func slashing(nibiru *app.NibiruApp) slashingkeeper.Keeper {
	return slashingkeeper.NewKeeper(nibiru.AppCodec(), nibiru.LegacyAmino(),
		nibiru.GetKey("slashing"), nibiru.StakingKeeper,
		authtypes.NewModuleAddress("gov").String())
}

func stores(nibiru *app.NibiruApp, ctx sdk.Context) mapping.Stores {
	kv := func(name string) storetypes.KVStore { return ctx.KVStore(nibiru.GetKey(name)) }
	return mapping.Stores{
		Bank: kv("bank"), Staking: kv("staking"), Slashing: kv("slashing"),
		Distribution: kv("distribution"), Gov: kv("gov"), TokenFactory: kv("tokenfactory"),
	}
}

// populate drives the real keepers through the state shapes the mapping
// must handle and returns the delegator used.
func populate(t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context) (sdk.Context, sdk.AccAddress) {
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
		slashing(nibiru).HandleValidatorSignature(ctx, cons.Bytes(), 10, h%2 == 0)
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
	_, err = nibiru.TokenFactoryKeeper.CreateDenom(ctx, &tftypes.MsgCreateDenom{Sender: del.String(), Subdenom: "apple"})
	require.NoError(t, err)

	// A wei remainder on the delegator.
	nibiru.BankKeeper.AddWei(ctx, del, uint256.NewInt(123))
	return ctx, del
}

func TestMapAll(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	ctx, del := populate(t, nibiru, ctx)

	var first []record
	report, err := mapping.MapAll(stores(nibiru, ctx), collect(&first))
	require.NoError(t, err)
	require.EqualValues(t, 2, report.Staking.Validators)
	require.GreaterOrEqual(t, report.Staking.Delegations, uint64(4))
	require.EqualValues(t, 2, report.Gov.Proposals)
	require.EqualValues(t, 1, report.Gov.Votes)
	require.EqualValues(t, 1, report.TokenFactory.Denoms)
	require.EqualValues(t, 2, report.Slashing.MissedSlots)
	require.True(t, report.Distribution.Expected.IsAllPositive())

	// Same input, same records in the same order.
	var second []record
	_, err = mapping.MapAll(stores(nibiru, ctx), collect(&second))
	require.NoError(t, err)
	require.Equal(t, digest(first), digest(second))

	byKey := map[string][]byte{}
	for _, r := range first {
		k := r.module + "/" + string(r.key)
		_, dup := byKey[k]
		require.False(t, dup, "duplicate record %s %x", r.module, r.key)
		byKey[k] = r.value
	}
	get := func(module string, key []byte, v any) {
		bz, ok := byKey[module+"/"+string(key)]
		require.True(t, ok, "missing %s %q", module, key)
		require.NoError(t, json.Unmarshal(bz, v))
	}

	// NIBI balance is in wei: unibi * 10^12 plus the remainder.
	var bal string
	get("bank", mapping.MapKey("balances", []byte(del.String()), []byte("unibi")), &bal)
	unibi := nibiru.BankKeeper.GetBalance(ctx, del, "unibi").Amount
	require.Equal(t, unibi.MulRaw(1_000_000_000_000).AddRaw(123).String(), bal)

	vals := nibiru.StakingKeeper.GetAllValidators(ctx)
	for _, v := range vals {
		var rec mapping.Validator
		get("staking", mapping.MapKey("validators", []byte(v.OperatorAddress)), &rec)
		require.Equal(t, v.Tokens.String(), rec.Tokens)
		cons, err := v.GetConsAddr()
		require.NoError(t, err)
		require.Equal(t, sdk.ConsAddress(cons).String(), rec.ConsensusAddress)
	}

	var entries []mapping.UnbondingEntry
	get("staking", mapping.MapKey("unbondings", []byte(del.String()), []byte(vals[0].OperatorAddress)), &entries)
	require.Len(t, entries, 1)
	require.Equal(t, "5000000", entries[0].Balance)

	var p mapping.Proposal
	get("gov", mapping.MapKey("proposals", mapping.U64Key(1)), &p)
	require.Equal(t, "voting_period", p.Status)
	var vote mapping.Vote
	get("gov", mapping.MapKey("votes", mapping.U64Key(1), []byte(testutilAddr(t, 2))), &vote)
	require.Equal(t, []mapping.VoteOption{{Option: "yes", Weight: "1"}}, vote.Options)

	var denom mapping.TFDenom
	get("tokenfactory", mapping.MapKey("denoms", []byte("tf/"+del.String()+"/apple")), &denom)
	require.Equal(t, del.String(), denom.Admin)
}

func testutilAddr(t *testing.T, i int) string {
	_, addrs := testutil.PrivKeyAddressPairs(3)
	return addrs[i].String()
}

func digest(rs []record) [32]byte {
	h := sha256.New()
	for _, r := range rs {
		h.Write([]byte(r.module))
		h.Write(r.key)
		h.Write(r.value)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// Every failure below starts from a clean, mapped state and breaks one
// thing in a cache branch.
func TestMapAllRejects(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	ctx, del := populate(t, nibiru, ctx)
	none := func(string) mapping.Sink { return func(_, _ []byte) error { return nil } }

	cases := []struct {
		name  string
		break_ func(ctx sdk.Context)
		want  string
	}{
		{"unknown bank key", func(ctx sdk.Context) {
			ctx.KVStore(nibiru.GetKey("bank")).Set([]byte{0x7f, 1}, []byte{1})
		}, "bank: unknown key 7f01"},
		{"unknown staking key", func(ctx sdk.Context) {
			ctx.KVStore(nibiru.GetKey("staking")).Set([]byte{0x99}, []byte{1})
		}, "staking: unknown key 99"},
		{"supply differs from balances", func(ctx sdk.Context) {
			store := ctx.KVStore(nibiru.GetKey("bank"))
			bz, err := sdkmath.NewInt(5).Marshal()
			require.NoError(t, err)
			store.Set(append(append([]byte{}, banktypes.SupplyKey...), "unibi"...), bz)
		}, "balances sum to"},
		{"shares differ from delegations", func(ctx sdk.Context) {
			v := nibiru.StakingKeeper.GetAllValidators(ctx)[0]
			v.DelegatorShares = v.DelegatorShares.Add(sdkmath.LegacyOneDec())
			nibiru.StakingKeeper.SetValidator(ctx, v)
		}, "delegations hold"},
		{"pool differs from bonded tokens", func(ctx sdk.Context) {
			bond := nibiru.StakingKeeper.BondDenom(ctx)
			require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, ctx,
				stakingtypes.BondedPoolName, sdk.NewCoins(sdk.NewInt64Coin(bond, 1))))
		}, "bonded pool holds"},
		{"gov account differs from deposits", func(ctx sdk.Context) {
			require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, ctx,
				"gov", sdk.NewCoins(sdk.NewInt64Coin("unibi", 1))))
		}, "gov account holds"},
		{"missed counter differs from slots", func(ctx sdk.Context) {
			sk := slashing(nibiru)
			for _, v := range nibiru.StakingKeeper.GetAllValidators(ctx) {
				cons, _ := v.GetConsAddr()
				info, found := sk.GetValidatorSigningInfo(ctx, cons)
				if found && info.MissedBlocksCounter > 0 {
					info.MissedBlocksCounter++
					sk.SetValidatorSigningInfo(ctx, cons, info)
				}
			}
		}, "missed slots, counter says"},
		{"wei remainder too large", func(ctx sdk.Context) {
			store := ctx.KVStore(nibiru.GetKey("bank"))
			key := append([]byte{15}, append([]byte(del.String()), 0)...)
			bz := make([]byte, len(store.Get(key)))
			bz[len(bz)-6] = 0xff // well above 10^12
			store.Set(key, bz)
		}, "not below 10^12"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache, _ := ctx.CacheContext()
			_, err := mapping.MapAll(stores(nibiru, cache), none)
			require.NoError(t, err, "clean state must map")
			tc.break_(cache)
			_, err = mapping.MapAll(stores(nibiru, cache), none)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// Vectors from cw-storage-plus: Map<&str, _> and Map<(&str, u64), _>.
func TestMapKey(t *testing.T) {
	require.Equal(t, []byte("\x00\x08balancesaddr"), mapping.MapKey("balances", []byte("addr")))
	require.Equal(t,
		append([]byte("\x00\x05votes\x00\x04addr"), 0, 0, 0, 0, 0, 0, 0, 7),
		mapping.MapKey("votes", []byte("addr"), mapping.U64Key(7)))
	require.Equal(t, []byte("params"), mapping.ItemKey("params"))
}

// The inventory names every prefix once per module and says what it does.
func TestInventory(t *testing.T) {
	inv := mapping.Inventory()
	require.Len(t, inv, 6)
	for module, prefixes := range inv {
		seen := map[string]bool{}
		for _, p := range prefixes {
			require.False(t, seen[string(p.Key)], "%s: prefix %x twice", module, p.Key)
			seen[string(p.Key)] = true
			require.NotEmpty(t, p.Meaning)
			require.Contains(t, []mapping.Action{mapping.Move, mapping.Check, mapping.Drop}, p.Action)
			if p.Action == mapping.Move {
				require.NotEmpty(t, p.Target, "%s: %x", module, p.Key)
			}
		}
	}
}
