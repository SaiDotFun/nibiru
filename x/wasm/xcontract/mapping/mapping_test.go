package mapping_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	evidenceexported "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/exported"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	govv1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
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

func TestMapAll(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	ctx, del, val2 := populate(t, nibiru, ctx)

	var first []record
	report, err := mapping.MapAll(stores(nibiru, ctx), nil, collect(&first))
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
	_, err = mapping.MapAll(stores(nibiru, ctx), nil, collect(&second))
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

	// Bank, staking and gov records keep their Go keys and bytes.
	bankStore := ctx.KVStore(nibiru.UnsafeFindStoreKey("bank"))
	balKey := banktypes.CreatePrefixedAccountStoreKey(del, []byte("unibi"))
	require.Equal(t, bankStore.Get(balKey), byKey["bank/"+string(balKey)])
	weiKey := append([]byte{15}, append([]byte(del.String()), 0)...)
	require.Equal(t, bankStore.Get(weiKey), byKey["bank/"+string(weiKey)])
	require.Equal(t, "123", report.Bank.NetWei.String())
	require.Equal(t, "123", report.EVMNetWei.String())
	var policy mapping.BankPolicy
	get("bank", mapping.ItemKey("policy"), &policy)
	require.Equal(t, mapping.GovModuleAddr.String(), policy.Authority)

	stakingStore := ctx.KVStore(nibiru.UnsafeFindStoreKey("staking"))
	vals := nibiru.StakingKeeper.GetAllValidators(ctx)
	for _, v := range vals {
		key := stakingtypes.GetValidatorKey(v.GetOperator())
		require.Equal(t, stakingStore.Get(key), byKey["staking/"+string(key)])
	}
	for _, r := range first {
		if r.module == "staking" || r.module == "gov" {
			require.NotEqual(t, byte(0x50), r.key[0], "historical info stays with the host")
		}
	}

	// Slashing: two misses of the second validator in chunk 0.
	v2, found := nibiru.StakingKeeper.GetValidator(ctx, val2)
	require.True(t, found)
	cons, err := v2.GetConsAddr()
	require.NoError(t, err)
	chunk := byKey["slashing/"+string(mapping.MapKey("chunks", cons, mapping.U32Key(0)))]
	require.Len(t, chunk, 32)
	ones := 0
	for _, b := range chunk {
		for ; b != 0; b &= b - 1 {
			ones++
		}
	}
	require.Equal(t, 2, ones)
	var info mapping.SigningInfo
	get("slashing", mapping.MapKey("info", cons), &info)
	require.Equal(t, "2", info.MissedBlocksCounter)

	// Distribution: one record per validator joins its three Go records.
	var vr mapping.ValidatorRewards
	get("distribution", mapping.MapKey("v", val2), &vr)
	got := nibiru.DistrKeeper.GetValidatorOutstandingRewards(ctx, val2).Rewards
	require.Len(t, vr.Outstanding, len(got))
	require.Equal(t, got[0].Amount.String(), vr.Outstanding[0].Amount)
	var w string
	get("distribution", mapping.MapKey("w", del), &w)
	require.Equal(t, testutilAddr(t, 2), w)

	var admin string
	gov := mapping.GovModuleAddr.String()
	get("tokenfactory", mapping.MapKey("admins", []byte("tf/"+gov+"/apple")), &admin)
	require.Equal(t, gov, admin)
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
	ctx, del, _ := populate(t, nibiru, ctx)
	cases := []struct {
		name   string
		break_ func(ctx sdk.Context)
		want   string
	}{
		{"unknown bank key", func(ctx sdk.Context) {
			ctx.KVStore(nibiru.UnsafeFindStoreKey("bank")).Set([]byte{0x7f, 1}, []byte{1})
		}, "bank: unknown key 7f01"},
		{"unknown staking key", func(ctx sdk.Context) {
			ctx.KVStore(nibiru.UnsafeFindStoreKey("staking")).Set([]byte{0x99}, []byte{1})
		}, "staking: unknown key 99"},
		{"supply differs from balances", func(ctx sdk.Context) {
			store := ctx.KVStore(nibiru.UnsafeFindStoreKey("bank"))
			bz, err := sdkmath.NewInt(5).Marshal()
			require.NoError(t, err)
			store.Set(append(append([]byte{}, banktypes.SupplyKey...), "uother"...), bz)
		}, "balances sum to"},
		{"shares differ from delegations", func(ctx sdk.Context) {
			v := nibiru.StakingKeeper.GetAllValidators(ctx)[0]
			v.DelegatorShares = v.DelegatorShares.Add(sdkmath.LegacyOneDec())
			nibiru.StakingKeeper.SetValidator(ctx, v)
		}, "delegations hold"},
		{"bonded pool short of bonded tokens", func(ctx sdk.Context) {
			for _, v := range nibiru.StakingKeeper.GetAllValidators(ctx) {
				if v.IsBonded() {
					v.Tokens = v.Tokens.AddRaw(1)
					nibiru.StakingKeeper.SetValidator(ctx, v)
					return
				}
			}
		}, "bonded pool holds"},
		{"distribution account short of the community pool", func(ctx sdk.Context) {
			pool := nibiru.DistrKeeper.GetFeePool(ctx)
			pool.CommunityPool = pool.CommunityPool.Add(sdk.NewInt64DecCoin("unibi", 1))
			nibiru.DistrKeeper.SetFeePool(ctx, pool)
		}, "distribution account holds"},
		{"last total power off", func(ctx sdk.Context) {
			total := nibiru.StakingKeeper.GetLastTotalPower(ctx)
			nibiru.StakingKeeper.SetLastTotalPower(ctx, total.AddRaw(1))
		}, "last total power is"},
		{"tokenfactory denom missing from the creator index", func(ctx sdk.Context) {
			store := ctx.KVStore(nibiru.UnsafeFindStoreKey("tokenfactory"))
			it := storetypes.KVStorePrefixIterator(store, tftypes.KeyPrefixCreatorIndexer.Prefix())
			var keys [][]byte
			for ; it.Valid(); it.Next() {
				keys = append(keys, append([]byte{}, it.Key()...))
			}
			it.Close()
			require.NotEmpty(t, keys)
			for _, k := range keys {
				store.Delete(k)
			}
		}, "creator index"},
		{"open proposal lost its deposits", func(ctx sdk.Context) {
			store := ctx.KVStore(nibiru.UnsafeFindStoreKey("gov"))
			it := storetypes.KVStorePrefixIterator(store, []byte{0x10})
			var keys [][]byte
			for ; it.Valid(); it.Next() {
				keys = append(keys, append([]byte{}, it.Key()...))
			}
			it.Close()
			require.NotEmpty(t, keys)
			for _, k := range keys {
				store.Delete(k)
			}
		}, "deposits sum to"},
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
		{"historical reference count off", func(ctx sdk.Context) {
			store := ctx.KVStore(nibiru.UnsafeFindStoreKey("distribution"))
			it := storetypes.KVStorePrefixIterator(store, []byte{0x05})
			key, val := append([]byte{}, it.Key()...), it.Value()
			it.Close()
			var h distrtypes.ValidatorHistoricalRewards
			require.NoError(t, h.Unmarshal(val))
			h.ReferenceCount = 3 - h.ReferenceCount
			bz, err := h.Marshal()
			require.NoError(t, err)
			store.Set(key, bz)
		}, "reference count"},
		{"unibi balance off by one", func(ctx sdk.Context) {
			store := ctx.KVStore(nibiru.UnsafeFindStoreKey("bank"))
			key := banktypes.CreatePrefixedAccountStoreKey(del, []byte("unibi"))
			var amt sdkmath.Int
			require.NoError(t, amt.Unmarshal(store.Get(key)))
			bz, err := amt.AddRaw(1).Marshal()
			require.NoError(t, err)
			store.Set(key, bz)
		}, "EVM NetWeiBlockDelta"},
		{"evidence stored under another hash", func(ctx sdk.Context) {
			store := ctx.KVStore(nibiru.UnsafeFindStoreKey("evidence"))
			it := storetypes.KVStorePrefixIterator(store, []byte{0x00})
			key, val := append([]byte{}, it.Key()...), append([]byte{}, it.Value()...)
			it.Close()
			store.Delete(key)
			key[len(key)-1] ^= 1
			store.Set(key, val)
		}, "hashes to"},
		{"wei remainder too large", func(ctx sdk.Context) {
			store := ctx.KVStore(nibiru.UnsafeFindStoreKey("bank"))
			key := append([]byte{15}, append([]byte(del.String()), 0)...)
			bz := make([]byte, len(store.Get(key)))
			bz[len(bz)-6] = 0xff // well above 10^12
			store.Set(key, bz)
		}, "not in (0, 10^12)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache, _ := ctx.CacheContext()
			_, err := mapping.Verify(stores(nibiru, cache), nil)
			require.NoError(t, err, "clean state must map")
			tc.break_(cache)
			_, err = mapping.Verify(stores(nibiru, cache), nil)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// TestReconcileSurplus: anyone can pay gov by bank send, and EVM transfers
// skip the blocked list, so coins beyond the records are reported, not fatal.
func TestReconcileSurplus(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	ctx, _, _ = populate(t, nibiru, ctx)
	stray := sdk.NewCoins(sdk.NewInt64Coin("unibi", 1), sdk.NewInt64Coin("ustray", 5))
	for _, name := range []string{stakingtypes.BondedPoolName, stakingtypes.NotBondedPoolName, distrtypes.ModuleName, "gov"} {
		require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, ctx, name, stray))
	}
	r, err := mapping.Verify(stores(nibiru, ctx), nil)
	require.NoError(t, err)
	require.Len(t, r.Surplus, 4)
	for name, extra := range r.Surplus {
		require.Equal(t, stray.String(), extra.String(), name)
	}
}

// TestMapEvidence: every x/evidence record comes out under its hash with the
// fields Go stored.
func TestMapEvidence(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	ctx, _, _ = populate(t, nibiru, ctx)
	store := ctx.KVStore(nibiru.UnsafeFindStoreKey("evidence"))
	got := map[string][]byte{}
	totals, err := mapping.MapEvidence(store, func(k, v []byte) error {
		got[string(k)] = append([]byte{}, v...)
		return nil
	})
	require.NoError(t, err)

	it := storetypes.KVStorePrefixIterator(store, []byte{0x00})
	defer it.Close()
	n := 0
	for ; it.Valid(); it.Next() {
		var ev evidenceexported.Evidence
		require.NoError(t, nibiru.AppCodec().UnmarshalInterface(it.Value(), &ev))
		e := ev.(*evidencetypes.Equivocation)
		var rec mapping.Equivocation
		require.NoError(t, json.Unmarshal(got[string(mapping.MapKey("evidence", it.Key()[1:]))], &rec))
		require.Equal(t, mapping.Equivocation{
			ConsensusAddress: e.GetConsensusAddress(), Height: fmt.Sprint(e.Height),
			TimeNs: fmt.Sprint(e.Time.UnixNano()), Power: fmt.Sprint(e.Power),
		}, rec)
		n++
	}
	require.Equal(t, 1, n)
	require.EqualValues(t, n, totals.Records)
	require.Len(t, got, n)
}

// Vectors from cw-storage-plus: Map<&[u8], _> and Map<(&[u8], u64), _>.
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
	require.Len(t, inv, 7)
	for module, prefixes := range inv {
		seen := map[string]bool{}
		for _, p := range prefixes {
			require.False(t, seen[string(p.Key)], "%s: prefix %x twice", module, p.Key)
			seen[string(p.Key)] = true
			require.NotEmpty(t, p.Meaning)
			require.Contains(t, []mapping.Action{mapping.Copy, mapping.Move, mapping.Check, mapping.Keep, mapping.Drop}, p.Action)
			if p.Action == mapping.Move {
				require.NotEmpty(t, p.Target, "%s: %x", module, p.Key)
			}
		}
	}
}

// TestMapScale maps a state with many delegators and reports records and
// time per module. Run with -v to see the numbers.
func TestMapScale(t *testing.T) {
	if testing.Short() {
		t.Skip("scale test")
	}
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	ctx, _, _ = populate(t, nibiru, ctx)
	staking := stakingkeeper.NewMsgServerImpl(nibiru.StakingKeeper)
	bond := nibiru.StakingKeeper.BondDenom(ctx)
	vals := nibiru.StakingKeeper.GetAllValidators(ctx)
	const n = 2000
	_, addrs := testutil.PrivKeyAddressPairs(n)
	for i, a := range addrs {
		require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, a, sdk.NewCoins(sdk.NewInt64Coin(bond, 10_000_000))))
		_, err := staking.Delegate(ctx, stakingtypes.NewMsgDelegate(a, vals[i%len(vals)].GetOperator(), sdk.NewInt64Coin(bond, 1_000_000)))
		require.NoError(t, err)
		if i%10 == 0 {
			_, err = staking.Undelegate(ctx, stakingtypes.NewMsgUndelegate(a, vals[i%len(vals)].GetOperator(), sdk.NewInt64Coin(bond, 100_000)))
			require.NoError(t, err)
		}
	}
	s := stores(nibiru, ctx)
	for _, mod := range []struct {
		name string
		run  func(mapping.Sink) error
	}{
		{"bank", func(o mapping.Sink) error { _, err := mapping.MapBank(s.Bank, nil, o); return err }},
		{"staking", func(o mapping.Sink) error { _, err := mapping.MapStaking(s.Staking, o); return err }},
		{"slashing", func(o mapping.Sink) error { _, err := mapping.MapSlashing(s.Slashing, o); return err }},
		{"distribution", func(o mapping.Sink) error { _, err := mapping.MapDistribution(s.Distribution, bond, o); return err }},
		{"gov", func(o mapping.Sink) error { _, err := mapping.MapGov(s.Gov, o); return err }},
		{"tokenfactory", func(o mapping.Sink) error { _, err := mapping.MapTokenFactory(s.TokenFactory, s.Bank, o); return err }},
	} {
		count, bytes := 0, 0
		start := time.Now()
		require.NoError(t, mod.run(func(k, v []byte) error { count++; bytes += len(k) + len(v); return nil }))
		t.Logf("%-12s %6d records %8d bytes %v", mod.name, count, bytes, time.Since(start))
	}
	_, err := mapping.MapAll(s, nil, func(string) mapping.Sink { return func(_, _ []byte) error { return nil } })
	require.NoError(t, err)
}
