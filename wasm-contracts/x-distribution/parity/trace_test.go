// Package parity records what the Go distribution keeper does on random
// operations, as messages for the x-distribution contract. The contract's
// tests replay the recording and must reach the same state, payments, events
// and errors after every step.
package parity

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"hash/fnv"
	"math/big"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	moduletestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module/testutil"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

const fixture = "../testdata/trace.jsonl"

var (
	out   = flag.String("out", "", "write the trace here instead of checking the fixture")
	seeds = flag.Int("seeds", 4, "number of independent sequences")
	steps = flag.Int("steps", 200, "operations per sequence")
)

// step is one contract call and its expected outcome.
type step struct {
	Height uint64 `json:"height"`
	Entry  string `json:"entry"` // init, execute, sudo, hooks (a sudo call) or query
	Sender string `json:"sender,omitempty"`
	Msg    any    `json:"msg"`
	// Staking is the staking state that the call may query.
	Staking any     `json:"staking,omitempty"`
	OK      bool    `json:"ok"`
	Data    any     `json:"data,omitempty"`
	Sends   []send  `json:"sends,omitempty"`
	Events  []event `json:"events,omitempty"`
	Balance string  `json:"balance"`
	State   string  `json:"state"` // hash of the sorted records
}

type send struct {
	To     string    `json:"to"`
	Amount sdk.Coins `json:"amount"`
}

type event struct {
	Type  string      `json:"type"`
	Attrs [][2]string `json:"attrs"`
}

type (
	obj  = map[string]any
	coin = sdk.Coin
)

// bank holds the distribution account's balance and records payments.
type bank struct {
	types.BankKeeper
	fees, balance sdk.Coins
	sends         []send
	blocked       sdk.AccAddress
}

func (b *bank) GetAllBalances(sdk.Context, sdk.AccAddress) sdk.Coins { return b.fees }
func (b *bank) BlockedAddr(a sdk.AccAddress) bool                    { return a.Equals(b.blocked) }

func (b *bank) SendCoinsFromModuleToModule(_ sdk.Context, _, _ string, amt sdk.Coins) error {
	b.fees = b.fees.Sub(amt...)
	b.balance = b.balance.Add(amt...)
	return nil
}

func (b *bank) SendCoinsFromAccountToModule(_ sdk.Context, _ sdk.AccAddress, _ string, amt sdk.Coins) error {
	b.balance = b.balance.Add(amt...)
	return nil
}

func (b *bank) SendCoinsFromModuleToAccount(_ sdk.Context, _ string, to sdk.AccAddress, amt sdk.Coins) error {
	if b.BlockedAddr(to) {
		return fmt.Errorf("blocked recipient")
	}
	b.balance = b.balance.Sub(amt...)
	b.sends = append(b.sends, send{to.String(), amt})
	return nil
}

type accounts struct{ types.AccountKeeper }

func (accounts) GetModuleAddress(name string) sdk.AccAddress { return authtypes.NewModuleAddress(name) }
func (accounts) GetModuleAccount(_ sdk.Context, name string) authtypes.ModuleAccountI {
	return authtypes.NewEmptyModuleAccount(name)
}

// staking follows the order of writes and hooks in x/staking's Delegate,
// Unbond, Slash and RemoveValidator. A consensus address equals its operator
// address here.
type staking struct {
	types.StakingKeeper
	vals map[string]stakingtypes.Validator
	dels map[string]stakingtypes.Delegation // key: validator bytes, delegator bytes
}

func (s *staking) Validator(_ sdk.Context, a sdk.ValAddress) stakingtypes.ValidatorI {
	if v, ok := s.vals[string(a)]; ok {
		return v
	}
	return nil
}

func (s *staking) ValidatorByConsAddr(ctx sdk.Context, a sdk.ConsAddress) stakingtypes.ValidatorI {
	return s.Validator(ctx, sdk.ValAddress(a))
}

func (s *staking) Delegation(_ sdk.Context, d sdk.AccAddress, v sdk.ValAddress) stakingtypes.DelegationI {
	if del, ok := s.dels[string(v)+string(d)]; ok {
		return del
	}
	return nil
}

func (s *staking) IterateDelegations(_ sdk.Context, d sdk.AccAddress, fn func(int64, stakingtypes.DelegationI) bool) {
	for i, v := range sortedKeys(s.vals) {
		if del, ok := s.dels[v+string(d)]; ok && fn(int64(i), del) {
			return
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type recorder struct {
	t       *testing.T
	r       *rand.Rand
	ctx     sdk.Context
	k       keeper.Keeper
	bank    *bank
	staking *staking
	enc     *json.Encoder
	dels    []sdk.AccAddress
	valSeq  int
	hooks   []any // hooks of the running staking operation
}

func (r *recorder) stake(v sdk.ValAddress) obj {
	val := r.staking.vals[string(v)]
	return obj{"operator": v.String(), "tokens": val.Tokens, "delegator_shares": val.DelegatorShares}
}

// stakingState is what x-staking's queries return for a delegator's
// delegations, or for every validator if d is nil.
func (r *recorder) stakingState(d sdk.AccAddress) any {
	vals, dels := []any{}, []any{}
	for _, key := range sortedKeys(r.staking.vals) {
		v := sdk.ValAddress(key)
		val := r.stake(v)
		val["rate"] = r.staking.vals[key].Commission.Rate
		vals = append(vals, val)
		if del, ok := r.staking.dels[key+string(d)]; ok {
			dels = append(dels, obj{"delegator": d.String(), "validator": v.String(), "shares": del.Shares})
		}
	}
	return obj{"validators": vals, "delegations": dels}
}

func (r *recorder) hook(name string, fields obj, err error) {
	if err != nil {
		panic(err)
	}
	r.hooks = append(r.hooks, obj{name: fields})
}

// run applies one operation atomically and records it.
func (r *recorder) run(s step, op func(ctx sdk.Context) (any, error)) bool {
	before, vals, dels := *r.bank, copyMap(r.staking.vals), copyMap(r.staking.dels)
	r.bank.sends, r.hooks = nil, nil
	ctx, write := r.ctx.WithEventManager(sdk.NewEventManager()).CacheContext()
	func() {
		defer func() {
			if p := recover(); p != nil {
				s.OK = false
			}
		}()
		data, err := op(ctx)
		s.OK, s.Data = err == nil, data
	}()
	if s.Msg == nil {
		s.Msg = obj{"hooks": obj{"hooks": r.hooks}}
	}
	if s.OK && s.Entry != "query" {
		write()
		s.Sends = r.bank.sends
		for _, e := range ctx.EventManager().Events() {
			ev := event{Type: e.Type, Attrs: [][2]string{}}
			for _, a := range e.Attributes {
				// The contract leaves out empty values.
				if a.Value != "" {
					ev.Attrs = append(ev.Attrs, [2]string{a.Key, a.Value})
				}
			}
			s.Events = append(s.Events, ev)
		}
	} else {
		*r.bank, r.staking.vals, r.staking.dels = before, vals, dels
	}
	s.Height = uint64(r.ctx.BlockHeight())
	s.Balance = r.bank.balance.String()
	s.State = r.hash()
	require.NoError(r.t, r.enc.Encode(s))
	if msg, broken := keeper.ModuleAccountInvariant(r.keeperWithBalance())(r.ctx); broken {
		r.t.Fatal(msg)
	}
	return s.OK
}

// keeperWithBalance answers the invariant's balance read with the
// distribution balance, which GetAllBalances otherwise reserves for fees.
func (r *recorder) keeperWithBalance() keeper.Keeper {
	b := &bank{fees: r.bank.balance}
	return newKeeper(b, r.staking)
}

func copyMap[V any](m map[string]V) map[string]V {
	c := make(map[string]V, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func (r *recorder) hash() string {
	var lines []string
	add := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	ctx, k := r.ctx, r.k
	add("p %s", k.GetFeePoolCommunityCoins(ctx))
	k.IterateValidatorCurrentRewards(ctx, func(v sdk.ValAddress, c types.ValidatorCurrentRewards) bool {
		add("v %s %d %s %s %s", v, c.Period, c.Rewards,
			k.GetValidatorAccumulatedCommission(ctx, v).Commission, k.GetValidatorOutstandingRewardsCoins(ctx, v))
		return false
	})
	k.IterateValidatorHistoricalRewards(ctx, func(v sdk.ValAddress, p uint64, h types.ValidatorHistoricalRewards) bool {
		add("h %s %d %s %d", v, p, h.CumulativeRewardRatio, h.ReferenceCount)
		return false
	})
	k.IterateDelegatorStartingInfos(ctx, func(v sdk.ValAddress, d sdk.AccAddress, i types.DelegatorStartingInfo) bool {
		add("d %s %s %d %s %d", v, d, i.PreviousPeriod, i.Stake, i.Height)
		return false
	})
	k.IterateValidatorSlashEvents(ctx, func(v sdk.ValAddress, h uint64, e types.ValidatorSlashEvent) bool {
		add("s %s %d %d %s", v, h, e.ValidatorPeriod, e.Fraction)
		return false
	})
	k.IterateDelegatorWithdrawAddrs(ctx, func(d, a sdk.AccAddress) bool {
		add("w %s %s", d, a)
		return false
	})
	sort.Strings(lines)
	h := fnv.New64a()
	h.Write([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%016x", h.Sum64())
}

// amount is log-uniform, so that small values meet very large ones.
func (r *recorder) amount(maxDigits int) sdkmath.Int {
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(1+r.r.Intn(maxDigits))), nil)
	return sdkmath.NewIntFromBigInt(new(big.Int).Rand(r.r, limit)).AddRaw(1)
}

func (r *recorder) coins() sdk.Coins {
	coins := sdk.Coins{}
	for _, denom := range []string{"unibi", "tf/nibi1abc/usdx", "erc20/0xAbC", "ibc/27394FB0"} {
		if r.r.Intn(3) == 0 {
			coins = coins.Add(sdk.NewCoin(denom, r.amount(24)))
		}
	}
	return coins
}

func (r *recorder) fraction() sdk.Dec {
	switch r.r.Intn(6) {
	case 0:
		return sdk.ZeroDec()
	case 1:
		return sdk.OneDec()
	case 2:
		return sdk.NewDecWithPrec(int64(r.r.Intn(101)), 2)
	}
	return sdk.NewDecWithPrec(r.r.Int63n(1e18), 18)
}

func (r *recorder) pickDel() sdk.AccAddress { return r.dels[r.r.Intn(len(r.dels))] }

// pick returns a random validator, or nil if there is none.
func (r *recorder) pickVal() sdk.ValAddress {
	keys := sortedKeys(r.staking.vals)
	if len(keys) == 0 {
		return nil
	}
	return sdk.ValAddress(keys[r.r.Intn(len(keys))])
}

func (r *recorder) delegate(ctx sdk.Context, d sdk.AccAddress, v sdk.ValAddress, amt sdkmath.Int) error {
	key := string(v) + string(d)
	val := r.staking.vals[string(v)]
	del, found := r.staking.dels[key]
	if found {
		r.hook("before_delegation_shares_modified", obj{"delegator": d.String(), "validator": r.stake(v), "shares": del.Shares},
			r.k.Hooks().BeforeDelegationSharesModified(ctx, d, v))
	} else {
		del = stakingtypes.NewDelegation(d, v, sdk.ZeroDec())
		r.hook("before_delegation_created", obj{"delegator": d.String(), "validator": r.stake(v)},
			r.k.Hooks().BeforeDelegationCreated(ctx, d, v))
	}
	val, shares := val.AddTokensFromDel(amt)
	del.Shares = del.Shares.Add(shares)
	r.staking.vals[string(v)], r.staking.dels[key] = val, del
	r.hook("after_delegation_modified", obj{"delegator": d.String(), "validator": r.stake(v), "shares": del.Shares},
		r.k.Hooks().AfterDelegationModified(ctx, d, v))
	return nil
}

func (r *recorder) unbond(ctx sdk.Context, d sdk.AccAddress, v sdk.ValAddress, all bool) error {
	key := string(v) + string(d)
	r.hook("before_delegation_shares_modified", obj{"delegator": d.String(), "validator": r.stake(v), "shares": r.staking.dels[key].Shares},
		r.k.Hooks().BeforeDelegationSharesModified(ctx, d, v))
	del := r.staking.dels[key]
	shares := del.Shares
	if !all {
		shares = shares.Mul(sdk.NewDecWithPrec(r.r.Int63n(1e18), 18))
	}
	del.Shares = del.Shares.Sub(shares)
	if del.Shares.IsZero() {
		delete(r.staking.dels, key)
	} else {
		r.staking.dels[key] = del
		r.hook("after_delegation_modified", obj{"delegator": d.String(), "validator": r.stake(v), "shares": del.Shares},
			r.k.Hooks().AfterDelegationModified(ctx, d, v))
	}
	val, _ := r.staking.vals[string(v)].RemoveDelShares(shares)
	r.staking.vals[string(v)] = val
	if val.DelegatorShares.IsZero() {
		r.hook("after_validator_removed", obj{"validator": v.String(), "cons_addr": sdk.ConsAddress(v).String()},
			r.k.Hooks().AfterValidatorRemoved(ctx, sdk.ConsAddress(v), v))
		delete(r.staking.vals, string(v))
	}
	return nil
}

func (r *recorder) createValidator(ctx sdk.Context) error {
	r.valSeq++
	v := sdk.ValAddress(address(byte(100 + r.valSeq%100)))
	if _, exists := r.staking.vals[string(v)]; exists {
		return nil
	}
	r.staking.vals[string(v)] = stakingtypes.Validator{
		OperatorAddress: v.String(), Tokens: sdk.ZeroInt(), DelegatorShares: sdk.ZeroDec(),
		Commission: stakingtypes.NewCommission(r.fraction(), sdk.OneDec(), sdk.OneDec()),
	}
	r.hook("after_validator_created", obj{"validator": v.String(), "consensus_pubkey": make([]byte, 32)}, r.k.Hooks().AfterValidatorCreated(ctx, v))
	return r.delegate(ctx, sdk.AccAddress(v), v, r.amount(15))
}

func (r *recorder) slash(ctx sdk.Context, v sdk.ValAddress) error {
	val := r.staking.vals[string(v)]
	burn := sdk.MinInt(sdk.NewDecFromInt(val.Tokens).Mul(r.fraction()).TruncateInt(), val.Tokens)
	fraction := sdk.NewDecFromInt(burn).QuoRoundUp(sdk.NewDecFromInt(val.Tokens))
	r.hook("before_validator_slashed", obj{"validator": r.stake(v), "fraction": fraction},
		r.k.Hooks().BeforeValidatorSlashed(ctx, v, fraction))
	r.staking.vals[string(v)] = val.RemoveTokens(burn)
	return nil
}

func (r *recorder) beginBlock() {
	r.ctx = r.ctx.WithBlockHeight(r.ctx.BlockHeight() + int64(1+r.r.Intn(3)))
	r.bank.fees = r.coins()
	var votes []abci.VoteInfo
	msgVotes, total := []any{}, int64(0)
	for _, key := range sortedKeys(r.staking.vals) {
		if r.r.Intn(5) == 0 {
			continue
		}
		power := r.r.Int63n(1_000_000)
		total += power
		votes = append(votes, abci.VoteInfo{Validator: abci.Validator{Address: []byte(key), Power: power}})
		msgVotes = append(msgVotes, obj{"validator": sdk.ConsAddress(key).String(), "power": power})
	}
	ok := r.run(step{
		Entry: "sudo", Msg: obj{"begin_block": obj{"fees": r.bank.fees, "votes": msgVotes}}, Staking: r.stakingState(nil),
	}, func(ctx sdk.Context) (any, error) {
		r.k.AllocateTokens(ctx, total, votes)
		return nil, nil
	})
	require.True(r.t, ok)
}

func (r *recorder) stakingOp(op func(ctx sdk.Context) error) {
	ok := r.run(step{Entry: "hooks"}, func(ctx sdk.Context) (any, error) { return nil, op(ctx) })
	require.True(r.t, ok)
}

func (r *recorder) next() {
	v, d := r.pickVal(), r.pickDel()
	val := r.staking.vals[string(v)]
	_, delegated := r.staking.dels[string(v)+string(d)]
	srv := keeper.NewMsgServerImpl(r.k)
	gov := authtypes.NewModuleAddress("gov")
	switch n := r.r.Intn(100); {
	case n < 25 || v == nil:
		if v == nil || r.r.Intn(12) == 0 {
			r.stakingOp(r.createValidator)
			return
		}
		r.beginBlock()
	case n < 40:
		if val.InvalidExRate() {
			return
		}
		r.stakingOp(func(ctx sdk.Context) error { return r.delegate(ctx, d, v, r.amount(20)) })
	case n < 50:
		if r.r.Intn(3) == 0 {
			d = sdk.AccAddress(v)
			_, delegated = r.staking.dels[string(v)+string(d)]
		}
		if delegated {
			all := r.r.Intn(2) == 0
			r.stakingOp(func(ctx sdk.Context) error { return r.unbond(ctx, d, v, all) })
		}
	case n < 58:
		if val.Tokens.IsPositive() {
			r.stakingOp(func(ctx sdk.Context) error { return r.slash(ctx, v) })
		}
	case n < 73:
		// Missing delegations are errors, and are worth a few steps.
		if !delegated && r.r.Intn(4) != 0 {
			d = sdk.AccAddress(v)
		}
		r.run(step{
			Entry: "execute", Sender: d.String(), Staking: r.stakingState(d),
			Msg: obj{"withdraw_delegator_reward": obj{"validator": v.String()}},
		}, func(ctx sdk.Context) (any, error) { return r.k.WithdrawDelegationRewards(ctx, d, v) })
	case n < 80:
		r.run(step{
			Entry: "execute", Sender: sdk.AccAddress(v).String(),
			Msg: obj{"withdraw_validator_commission": obj{}},
		}, func(ctx sdk.Context) (any, error) {
			coins, err := r.k.WithdrawValidatorCommission(ctx, v)
			return append(sdk.Coins{}, coins...), err
		})
	case n < 84:
		to := append(r.dels, r.bank.blocked)[r.r.Intn(len(r.dels)+1)]
		if r.r.Intn(2) == 0 {
			d = sdk.AccAddress(v)
		}
		r.run(step{
			Entry: "execute", Sender: d.String(),
			Msg: obj{"set_withdraw_address": obj{"withdraw_address": to.String()}},
		}, func(ctx sdk.Context) (any, error) { return nil, r.k.SetWithdrawAddr(ctx, d, to) })
	case n < 87:
		amt := r.coins()
		r.run(step{
			Entry: "execute", Sender: d.String(), Msg: obj{"fund_community_pool": obj{"amount": amt}},
		}, func(ctx sdk.Context) (any, error) { return nil, r.k.FundCommunityPool(ctx, amt, d) })
	case n < 90:
		amt, _ := r.k.GetFeePoolCommunityCoins(r.ctx).TruncateDecimal()
		if r.r.Intn(3) == 0 {
			amt = r.coins()
		}
		if amt.Empty() {
			return
		}
		sender := gov
		if r.r.Intn(4) == 0 {
			sender = d
		}
		r.run(step{
			Entry: "execute", Sender: sender.String(),
			Msg: obj{"community_pool_spend": obj{"recipient": d.String(), "amount": amt}},
		}, func(ctx sdk.Context) (any, error) {
			_, err := srv.CommunityPoolSpend(ctx, &types.MsgCommunityPoolSpend{
				Authority: sender.String(), Recipient: d.String(), Amount: amt,
			})
			return nil, err
		})
	case n < 92:
		p := types.DefaultParams()
		p.CommunityTax, p.WithdrawAddrEnabled = r.fraction(), r.r.Intn(3) != 0
		if r.r.Intn(4) == 0 {
			p.CommunityTax = p.CommunityTax.Add(sdk.OneDec())
		}
		r.run(step{
			Entry: "execute", Sender: gov.String(),
			Msg: obj{"update_params": obj{"params": obj{
				"community_tax": p.CommunityTax, "withdraw_addr_enabled": p.WithdrawAddrEnabled,
			}}},
		}, func(ctx sdk.Context) (any, error) {
			_, err := srv.UpdateParams(ctx, &types.MsgUpdateParams{Authority: gov.String(), Params: p})
			return nil, err
		})
	case n < 93:
		// Governance and staking change commission outside this module.
		val.Commission.Rate = r.fraction()
		r.staking.vals[string(v)] = val
	default:
		if r.r.Intn(2) == 0 {
			d = sdk.AccAddress(v)
		}
		r.run(step{
			Entry: "query", Staking: r.stakingState(d),
			Msg: obj{"delegation_total_rewards": obj{"delegator": d.String()}},
		}, func(ctx sdk.Context) (any, error) {
			res, err := keeper.NewQuerier(r.k).DelegationTotalRewards(ctx, &types.QueryDelegationTotalRewardsRequest{
				DelegatorAddress: d.String(),
			})
			if err != nil {
				return nil, err
			}
			rewards := []any{}
			for _, rew := range res.Rewards {
				rewards = append(rewards, obj{"validator": rew.ValidatorAddress, "reward": append(sdk.DecCoins{}, rew.Reward...)})
			}
			return obj{"rewards": rewards, "total": append(sdk.DecCoins{}, res.Total...)}, nil
		})
	}
}

func address(tag byte) []byte { return bytes.Repeat([]byte{tag}, 20) }

var storeKey = sdk.NewKVStoreKey(types.StoreKey)

func newKeeper(b *bank, s *staking) keeper.Keeper {
	cdc := moduletestutil.MakeTestEncodingConfig(distribution.AppModuleBasic{}).Codec
	return keeper.NewKeeper(cdc, storeKey, accounts{}, b, s, "fee_collector", authtypes.NewModuleAddress("gov").String())
}

func record(t *testing.T, seed int64, enc *json.Encoder) {
	b := &bank{blocked: authtypes.NewModuleAddress(types.ModuleName)}
	s := &staking{vals: map[string]stakingtypes.Validator{}, dels: map[string]stakingtypes.Delegation{}}
	r := &recorder{
		t: t, r: rand.New(rand.NewSource(seed)), enc: enc, bank: b, staking: s, k: newKeeper(b, s),
		ctx: testutil.DefaultContextWithDB(t, storeKey, sdk.NewTransientStoreKey("t")).Ctx.WithBlockHeight(2),
	}
	for i := byte(1); i <= 6; i++ {
		r.dels = append(r.dels, address(i))
	}
	params := types.DefaultParams()
	r.run(step{Entry: "init", Msg: obj{
		"config": obj{
			"authority":      authtypes.NewModuleAddress("gov").String(),
			"module_account": b.blocked.String(), "base_denom": "unibi",
		},
		"params":         obj{"community_tax": params.CommunityTax, "withdraw_addr_enabled": true},
		"community_pool": []coin{},
	}}, func(ctx sdk.Context) (any, error) {
		r.k.SetFeePool(ctx, types.InitialFeePool())
		return nil, r.k.SetParams(ctx, params)
	})
	for i := 0; i < *steps; i++ {
		r.next()
	}
}

func TestTrace(t *testing.T) {
	// Package app sets these when a test in this package imports it, and then
	// seals the config, so set them only when it has not.
	if config := sdk.GetConfig(); config.GetBech32AccountAddrPrefix() != "nibi" {
		config.SetBech32PrefixForAccount("nibi", "nibipub")
		config.SetBech32PrefixForValidator("nibivaloper", "nibivaloperpub")
		config.SetBech32PrefixForConsensusNode("nibivalcons", "nibivalconspub")
	}
	sdk.DefaultBondDenom = "unibi"

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	for seed := 0; seed < *seeds; seed++ {
		record(t, int64(seed), json.NewEncoder(w))
	}
	require.NoError(t, w.Flush())
	if *out != "" {
		require.NoError(t, os.WriteFile(*out, buf.Bytes(), 0o644))
		return
	}
	want, err := os.ReadFile(fixture)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, buf.Bytes()),
		"the Go module no longer matches %s; regenerate it with -out=%s", fixture, fixture)
}
