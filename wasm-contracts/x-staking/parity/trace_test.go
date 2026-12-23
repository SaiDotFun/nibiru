// Package parity records what the Go staking module does on a random sequence
// of calls. The Rust tests replay the recording against the contract.
package parity

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"testing"
	"time"

	sdkerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	moduletestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module/testutil"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	denom       = "unibi"
	defaultFile = "../testdata/trace.jsonl"
)

type obj = map[string]any

// step is one call: its block, input, result, effects and store changes.
type step struct {
	Height int64  `json:"height"`
	Time   string `json:"time"`
	// One of the next three is set.
	Execute obj    `json:"execute,omitempty"`
	Sudo    obj    `json:"sudo,omitempty"`
	End     bool   `json:"end_block,omitempty"`
	Sender  string `json:"sender,omitempty"`
	// Error is "codespace/code", or "other" for panics and plain errors.
	Error   string `json:"error,omitempty"`
	Data    any    `json:"data,omitempty"`
	Effects []obj  `json:"effects,omitempty"`
	// Base64 key to base64 value, or null when the key was deleted.
	Store map[string]*string `json:"store,omitempty"`
}

// recorder stands in for bank, distribution and slashing, and lists the calls
// staking makes to them in the contract's format.
type recorder struct {
	types.AccountKeeper
	types.BankKeeper
	k       *keeper.Keeper
	effects []obj
	seen    int
}

func (r *recorder) GetModuleAddress(name string) sdk.AccAddress {
	return authtypes.NewModuleAddress(name)
}

// add records an effect after any native events emitted before it.
func (r *recorder) add(ctx sdk.Context, effect obj) {
	events := ctx.EventManager().Events()
	for ; r.seen < len(events); r.seen++ {
		attributes := [][2]string{}
		for _, a := range events[r.seen].Attributes {
			attributes = append(attributes, [2]string{a.Key, a.Value})
		}
		r.effects = append(r.effects, obj{"event": obj{
			"type": events[r.seen].Type, "attributes": attributes,
		}})
	}
	if effect != nil {
		r.effects = append(r.effects, effect)
	}
}

func coin(coins sdk.Coins) obj {
	return obj{"denom": denom, "amount": coins.AmountOf(denom).String()}
}

func (r *recorder) SendCoinsFromModuleToModule(ctx sdk.Context, _, to string, c sdk.Coins) error {
	r.add(ctx, obj{"move_pool": obj{"to": to, "amount": coin(c)}})
	return nil
}

func (r *recorder) UndelegateCoinsFromModuleToAccount(ctx sdk.Context, _ string, to sdk.AccAddress, c sdk.Coins) error {
	r.add(ctx, obj{"undelegate_coins": obj{"delegator": to.String(), "amount": coin(c)}})
	return nil
}

func (r *recorder) DelegateCoinsFromAccountToModule(ctx sdk.Context, from sdk.AccAddress, pool string, c sdk.Coins) error {
	r.add(ctx, obj{"delegate_coins": obj{"delegator": from.String(), "pool": pool, "amount": coin(c)}})
	return nil
}

func (r *recorder) BurnCoins(ctx sdk.Context, pool string, c sdk.Coins) error {
	r.add(ctx, obj{"burn": obj{"pool": pool, "amount": coin(c)}})
	return nil
}

func (r *recorder) hook(ctx sdk.Context, name string, fields obj) error {
	r.add(ctx, obj{"hook": obj{name: fields}})
	return nil
}

func (r *recorder) stake(ctx sdk.Context, val sdk.ValAddress) obj {
	v := r.k.Validator(ctx, val)
	return obj{
		"operator": val.String(), "tokens": v.GetTokens().String(),
		"delegator_shares": v.GetDelegatorShares().String(),
	}
}

func (r *recorder) AfterValidatorCreated(ctx sdk.Context, val sdk.ValAddress) error {
	pk, err := r.k.Validator(ctx, val).ConsPubKey()
	if err != nil {
		return err
	}
	return r.hook(ctx, "after_validator_created", obj{"validator": val.String(), "consensus_pubkey": pk.Bytes()})
}

func (r *recorder) AfterValidatorRemoved(ctx sdk.Context, cons sdk.ConsAddress, val sdk.ValAddress) error {
	return r.hook(ctx, "after_validator_removed", obj{"validator": val.String(), "cons_addr": cons.String()})
}

func (r *recorder) AfterValidatorBonded(ctx sdk.Context, cons sdk.ConsAddress, val sdk.ValAddress) error {
	return r.hook(ctx, "after_validator_bonded", obj{"validator": val.String(), "cons_addr": cons.String()})
}

func (r *recorder) BeforeDelegationCreated(ctx sdk.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	return r.hook(ctx, "before_delegation_created", obj{"delegator": del.String(), "validator": r.stake(ctx, val)})
}

func (r *recorder) delegation(ctx sdk.Context, name string, del sdk.AccAddress, val sdk.ValAddress) error {
	return r.hook(ctx, name, obj{
		"delegator": del.String(), "validator": r.stake(ctx, val),
		"shares": r.k.Delegation(ctx, del, val).GetShares().String(),
	})
}

func (r *recorder) BeforeDelegationSharesModified(ctx sdk.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	return r.delegation(ctx, "before_delegation_shares_modified", del, val)
}

func (r *recorder) AfterDelegationModified(ctx sdk.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	return r.delegation(ctx, "after_delegation_modified", del, val)
}

func (r *recorder) BeforeValidatorSlashed(ctx sdk.Context, val sdk.ValAddress, fraction sdk.Dec) error {
	return r.hook(ctx, "before_validator_slashed", obj{"validator": r.stake(ctx, val), "fraction": fraction.String()})
}

// Distribution and slashing ignore these four.
func (r *recorder) BeforeValidatorModified(sdk.Context, sdk.ValAddress) error { return nil }
func (r *recorder) AfterValidatorBeginUnbonding(sdk.Context, sdk.ConsAddress, sdk.ValAddress) error {
	return nil
}
func (r *recorder) BeforeDelegationRemoved(sdk.Context, sdk.AccAddress, sdk.ValAddress) error {
	return nil
}
func (r *recorder) AfterUnbondingInitiated(sdk.Context, uint64) error { return nil }

type fixture struct {
	rng        *rand.Rand
	ctx        sdk.Context
	key        *storetypes.KVStoreKey
	rec        *recorder
	msgs       types.MsgServer
	delegators []sdk.AccAddress
	keys       []*ed25519.PrivKey
	out        []step
	host       *vmHost // Runs the contract. Nil for the native module.
}

func newFixture(t *testing.T, seed int64) *fixture {
	config := sdk.GetConfig()
	prefix := appconst.AccountAddressPrefix
	config.SetBech32PrefixForAccount(prefix, prefix+"pub")
	config.SetBech32PrefixForValidator(prefix+"valoper", prefix+"valoperpub")
	config.SetBech32PrefixForConsensusNode(prefix+"valcons", prefix+"valconspub")

	key := sdk.NewKVStoreKey(types.StoreKey)
	testCtx := testutil.DefaultContextWithDB(t, key, sdk.NewTransientStoreKey("transient_test"))
	encoding := moduletestutil.MakeTestEncodingConfig()
	types.RegisterInterfaces(encoding.InterfaceRegistry)
	rec := &recorder{}
	k := keeper.NewKeeper(encoding.Codec, key, rec, rec, authtypes.NewModuleAddress("gov").String())
	rec.k = k
	k.SetHooks(rec)

	f := &fixture{
		rng: rand.New(rand.NewSource(seed)), key: key, rec: rec,
		msgs: keeper.NewMsgServerImpl(k),
		ctx: testCtx.Ctx.WithBlockHeader(tmproto.Header{
			Height: 5, Time: time.Unix(1_798_000_000, 123_000_000).UTC(),
		}).WithConsensusParams(&tmproto.ConsensusParams{
			Validator: &tmproto.ValidatorParams{PubKeyTypes: []string{"ed25519"}},
		}),
	}
	for i := range 8 {
		address := bytes.Repeat([]byte{byte(37*i + 11)}, 20)
		if i == 7 {
			address = bytes.Repeat([]byte{60}, 32) // A contract.
		}
		f.delegators = append(f.delegators, address)
		f.keys = append(f.keys, ed25519.GenPrivKeyFromSecret([]byte{byte(i)}))
	}
	return f
}

func (f *fixture) dump() map[string]string {
	store := map[string]string{}
	records := f.ctx.KVStore(f.key)
	if f.host != nil {
		records = f.host.store(f.ctx)
	}
	iterator := records.Iterator(nil, nil)
	defer iterator.Close()
	for ; iterator.Valid(); iterator.Next() {
		switch iterator.Key()[0] {
		case types.UnbondingIndexKey[0], types.UnbondingTypeKey[0],
			types.HistoricalInfoKey[0], types.ValidatorUpdatesKey[0]:
			continue // The contract does not keep these.
		}
		value := iterator.Value()
		switch iterator.Key()[0] {
		case types.UnbondingDelegationByValIndexKey[0], types.RedelegationByValSrcIndexKey[0],
			types.RedelegationByValDstIndexKey[0]:
			value = nil // The contract stores one byte. Nothing reads it.
		}
		store[base64.StdEncoding.EncodeToString(iterator.Key())] = base64.StdEncoding.EncodeToString(value)
	}
	return store
}

func (f *fixture) record(s step, call func(ctx sdk.Context) (any, error)) {
	s.Height, s.Time = f.ctx.BlockHeight(), strconv.FormatInt(f.ctx.BlockTime().UnixNano(), 10)
	before := f.dump()
	f.rec.effects, f.rec.seen = nil, 0
	ctx, commit := f.ctx.CacheContext()
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	func() {
		defer func() {
			if recover() != nil {
				s.Error = "other"
			}
		}()
		data, err := call(ctx)
		if err != nil {
			s.Error = "other"
			codespace, code, _ := sdkerrors.ABCIInfo(err, false)
			// The Wasm module's code stands for contract errors without one.
			if code != 1 && codespace != wasmtypes.DefaultCodespace {
				s.Error = fmt.Sprintf("%s/%d", codespace, code)
			}
			return
		}
		s.Data = data
	}()
	if s.Error == "" {
		f.rec.add(ctx, nil)
		commit()
		s.Effects = f.rec.effects
		after := f.dump()
		s.Store = map[string]*string{}
		for key, value := range after {
			if old, ok := before[key]; !ok || old != value {
				s.Store[key] = &value
			}
		}
		for key := range before {
			if _, ok := after[key]; !ok {
				s.Store[key] = nil
			}
		}
	}
	f.out = append(f.out, s)
}

func (f *fixture) execute(sender sdk.AccAddress, name string, fields obj, msg sdk.Msg, call func(ctx sdk.Context) (any, error)) {
	f.record(step{Sender: sender.String(), Execute: obj{name: fields}}, func(ctx sdk.Context) (any, error) {
		if err := msg.ValidateBasic(); err != nil {
			return nil, err
		}
		return call(ctx)
	})
}

func (f *fixture) amount() sdk.Coin {
	d := denom
	if f.rng.Intn(40) == 0 {
		d = "uother"
	}
	if f.rng.Intn(40) == 0 {
		return sdk.NewInt64Coin(d, 0)
	}
	limit := []int64{10, 10_000, 5_000_000, 900_000_000_000}[f.rng.Intn(4)]
	return sdk.NewInt64Coin(d, 1+f.rng.Int63n(limit))
}

func (f *fixture) dec(choices ...string) sdk.Dec {
	return sdkmath.LegacyMustNewDecFromStr(choices[f.rng.Intn(len(choices))])
}

func coinOf(c sdk.Coin) obj { return obj{"denom": c.Denom, "amount": c.Amount.String()} }

// operator is any account. validator is usually one that exists.
func (f *fixture) operator() sdk.ValAddress {
	return sdk.ValAddress(f.delegators[f.rng.Intn(len(f.delegators))])
}

func (f *fixture) validator() sdk.ValAddress {
	validators := f.rec.k.GetAllValidators(f.ctx)
	if len(validators) == 0 || f.rng.Intn(15) == 0 {
		return f.operator()
	}
	return validators[f.rng.Intn(len(validators))].GetOperator()
}

func (f *fixture) create() {
	operator := f.operator()
	pk := f.keys[f.rng.Intn(len(f.keys))].PubKey()
	rates := types.NewCommissionRates(f.dec("0.01", "0.05", "0.05", "0.05", "0.1"), f.dec("0.05", "0.2", "0.2", "1"), f.dec("0.01", "0.01", "0.3"))
	value, minSelf := f.amount(), sdk.NewInt(1+f.rng.Int63n(2000))
	if f.rng.Intn(4) > 0 {
		value = sdk.NewInt64Coin(denom, 2_000_000+f.rng.Int63n(50_000_000))
	}
	msg, err := types.NewMsgCreateValidator(operator, pk, value, types.Description{Moniker: "val"}, rates, minSelf)
	if err != nil {
		panic(err)
	}
	f.execute(sdk.AccAddress(operator), "create_validator", obj{
		"description": description(msg.Description),
		"commission": obj{
			"rate": rates.Rate.String(), "max_rate": rates.MaxRate.String(), "max_change_rate": rates.MaxChangeRate.String(),
		},
		"min_self_delegation": minSelf.String(), "pubkey": pk.Bytes(), "value": coinOf(value),
	}, msg, func(ctx sdk.Context) (any, error) {
		_, err := f.msgs.CreateValidator(ctx, msg)
		return nil, err
	})
}

func description(d types.Description) obj {
	return obj{
		"moniker": d.Moniker, "identity": d.Identity, "website": d.Website,
		"security_contact": d.SecurityContact, "details": d.Details,
	}
}

func (f *fixture) edit() {
	operator := f.validator()
	msg := types.NewMsgEditValidator(operator, types.Description{
		Moniker: types.DoNotModifyDesc, Details: strconv.Itoa(f.rng.Intn(100)),
	}, nil, nil)
	fields := obj{"description": description(msg.Description)}
	if f.rng.Intn(3) > 0 {
		rate := f.dec("0.01", "0.05", "0.06", "0.07", "0.2", "1.1")
		msg.CommissionRate, fields["commission_rate"] = &rate, rate.String()
	}
	if f.rng.Intn(4) == 0 {
		minSelf := sdk.NewInt(f.rng.Int63n(5000))
		msg.MinSelfDelegation, fields["min_self_delegation"] = &minSelf, minSelf.String()
	}
	f.execute(sdk.AccAddress(operator), "edit_validator", fields, msg, func(ctx sdk.Context) (any, error) {
		_, err := f.msgs.EditValidator(ctx, msg)
		return nil, err
	})
}

func (f *fixture) delegate() {
	delegator, val, amount := f.delegators[f.rng.Intn(8)], f.validator(), f.amount()
	msg := types.NewMsgDelegate(delegator, val, amount)
	f.execute(delegator, "delegate", obj{"validator": val.String(), "amount": coinOf(amount)}, msg,
		func(ctx sdk.Context) (any, error) {
			_, err := f.msgs.Delegate(ctx, msg)
			return nil, err
		})
}

// held picks an existing delegation, and part or all of its tokens.
func (f *fixture) held() (sdk.AccAddress, sdk.ValAddress, sdk.Coin) {
	delegations := f.rec.k.GetAllDelegations(f.ctx)
	if len(delegations) == 0 || f.rng.Intn(12) == 0 {
		return f.delegators[f.rng.Intn(8)], f.validator(), f.amount()
	}
	d := delegations[f.rng.Intn(len(delegations))]
	v := f.rec.k.Validator(f.ctx, d.GetValidatorAddr())
	tokens := v.TokensFromShares(d.Shares).TruncateInt()
	if f.rng.Intn(3) > 0 {
		tokens = tokens.MulRaw(f.rng.Int63n(100)).QuoRaw(100)
	}
	return d.GetDelegatorAddr(), d.GetValidatorAddr(), sdk.NewCoin(denom, tokens)
}

func (f *fixture) undelegate() {
	delegator, val, amount := f.held()
	msg := types.NewMsgUndelegate(delegator, val, amount)
	f.execute(delegator, "undelegate", obj{"validator": val.String(), "amount": coinOf(amount)}, msg,
		func(ctx sdk.Context) (any, error) {
			res, err := f.msgs.Undelegate(ctx, msg)
			if err != nil {
				return nil, err
			}
			return completion(res.CompletionTime), nil
		})
}

func completion(t time.Time) obj {
	if t.IsZero() {
		return obj{"completion_time": nil}
	}
	return obj{"completion_time": strconv.FormatInt(t.UnixNano(), 10)}
}

func (f *fixture) redelegate() {
	delegator, src, amount := f.held()
	dst := f.validator()
	msg := types.NewMsgBeginRedelegate(delegator, src, dst, amount)
	f.execute(delegator, "begin_redelegate", obj{
		"validator_src": src.String(), "validator_dst": dst.String(), "amount": coinOf(amount),
	}, msg, func(ctx sdk.Context) (any, error) {
		res, err := f.msgs.BeginRedelegate(ctx, msg)
		if err != nil {
			return nil, err
		}
		return completion(res.CompletionTime), nil
	})
}

func (f *fixture) cancel() {
	delegator, val, amount, height := f.delegators[0], f.validator(), f.amount(), int64(f.rng.Intn(3))
	var all []types.UnbondingDelegation
	f.rec.k.IterateUnbondingDelegations(f.ctx, func(_ int64, u types.UnbondingDelegation) bool {
		all = append(all, u)
		return false
	})
	if len(all) > 0 && f.rng.Intn(8) > 0 {
		u := all[f.rng.Intn(len(all))]
		entry := u.Entries[f.rng.Intn(len(u.Entries))]
		delegator = sdk.MustAccAddressFromBech32(u.DelegatorAddress)
		val, _ = sdk.ValAddressFromBech32(u.ValidatorAddress)
		height = entry.CreationHeight
		amount = sdk.NewCoin(denom, entry.Balance.MulRaw(1+f.rng.Int63n(5)).QuoRaw(4))
	}
	msg := types.NewMsgCancelUnbondingDelegation(delegator, val, height, amount)
	f.execute(delegator, "cancel_unbonding_delegation", obj{
		"validator": val.String(), "amount": coinOf(amount), "creation_height": height,
	}, msg, func(ctx sdk.Context) (any, error) {
		_, err := f.msgs.CancelUnbondingDelegation(ctx, msg)
		return nil, err
	})
}

func (f *fixture) slash() {
	validators := f.rec.k.GetAllValidators(f.ctx)
	if len(validators) == 0 {
		return
	}
	v := validators[f.rng.Intn(len(validators))]
	cons, err := v.GetConsAddr()
	if err != nil {
		panic(err)
	}
	height := f.ctx.BlockHeight() - f.rng.Int63n(12)
	power := v.PotentialConsensusPower(sdk.DefaultPowerReduction) + f.rng.Int63n(3)
	factor := f.dec("0.0001", "0.0001", "0.05", "0.05", "0.05", "0.05", "0.333333333333333333", "0.5", "1")
	jail := f.rng.Intn(3) == 0
	f.slashing("slash", obj{
		"consensus_address": cons.Bytes(), "infraction_height": strconv.FormatInt(height, 10),
		"power": strconv.FormatInt(power, 10), "fraction": factor.String(), "jail": jail,
	}, func(ctx sdk.Context) (any, error) {
		if f.host != nil {
			return f.host.slashing(ctx, obj{"slash": obj{
				"consensus_address": cons.Bytes(), "infraction_height": strconv.FormatInt(height, 10),
				"power": strconv.FormatInt(power, 10), "fraction": factor.String(), "jail": jail,
			}})
		}
		burned := f.rec.k.Slash(ctx, cons, height, power, factor)
		if jail {
			f.rec.k.Jail(ctx, cons)
		}
		return burned.String(), nil
	})
}

// slashing records a call from the x/slashing contract.
func (f *fixture) slashing(name string, fields obj, call func(ctx sdk.Context) (any, error)) {
	f.record(step{Sender: authtypes.NewModuleAddress("slashing").String(), Execute: obj{name: fields}}, call)
}

func (f *fixture) unjail() {
	cons := sdk.ConsAddress(f.keys[f.rng.Intn(8)].PubKey().Address())
	for _, v := range f.rec.k.GetAllValidators(f.ctx) {
		if v.Jailed && f.rng.Intn(4) > 0 {
			cons, _ = v.GetConsAddr()
			break
		}
	}
	f.slashing("unjail", obj{"consensus_address": cons.Bytes()}, func(ctx sdk.Context) (any, error) {
		if f.host != nil {
			return f.host.slashing(ctx, obj{"unjail": obj{"consensus_address": cons.Bytes()}})
		}
		f.rec.k.Unjail(ctx, cons)
		return nil, nil
	})
}

func (f *fixture) endBlock() {
	f.record(step{End: true}, func(ctx sdk.Context) (any, error) {
		updates := []obj{}
		for _, u := range f.rec.k.BlockValidatorUpdates(ctx) {
			updates = append(updates, obj{"pubkey": u.PubKey.GetEd25519(), "power": u.Power})
		}
		return updates, nil
	})
	header := f.ctx.BlockHeader()
	header.Height++
	header.Time = header.Time.Add(time.Duration(1+f.rng.Int63n(5*3600)) * time.Second)
	f.ctx = f.ctx.WithBlockHeader(header)
}

func (f *fixture) run(steps int) {
	params := types.NewParams(30*time.Hour, 4, 3, 0, denom, sdkmath.LegacyMustNewDecFromStr("0.05"))
	f.record(step{Sudo: obj{"update_params": obj{
		"unbonding_time": strconv.FormatInt(int64(params.UnbondingTime), 10), "max_validators": params.MaxValidators,
		"max_entries": params.MaxEntries, "historical_entries": params.HistoricalEntries,
		"bond_denom": params.BondDenom, "min_commission_rate": params.MinCommissionRate.String(),
	}}}, func(ctx sdk.Context) (any, error) {
		_, err := f.msgs.UpdateParams(ctx, &types.MsgUpdateParams{Authority: f.rec.k.GetAuthority(), Params: params})
		return nil, err
	})

	weighted := []struct {
		weight int
		call   func()
	}{
		{10, f.create}, {4, f.edit}, {14, f.delegate}, {14, f.undelegate}, {12, f.redelegate}, {8, f.cancel},
		{6, f.slash}, {6, f.unjail}, {20, f.endBlock},
	}
	total := 0
	for _, w := range weighted {
		total += w.weight
	}
	for len(f.out) < steps {
		pick := f.rng.Intn(total)
		for _, w := range weighted {
			if pick -= w.weight; pick < 0 {
				w.call()
				break
			}
		}
	}
}

// TestTrace fails when the Go module no longer does what the recording says.
//
// STAKING_TRACE writes a recording to another path, with STAKING_STEPS calls
// from seed STAKING_SEED, for a longer replay in Rust.
func TestTrace(t *testing.T) {
	path, steps, seed := os.Getenv("STAKING_TRACE"), 250, int64(1)
	var err error
	if path != "" {
		steps, err = strconv.Atoi(os.Getenv("STAKING_STEPS"))
		require.NoError(t, err)
		seed, err = strconv.ParseInt(os.Getenv("STAKING_SEED"), 10, 64)
		require.NoError(t, err)
	}
	f := newFixture(t, seed)
	f.run(steps)

	var buffer bytes.Buffer
	writer := bufio.NewWriter(&buffer)
	for _, s := range f.out {
		line, err := json.Marshal(s)
		require.NoError(t, err)
		fmt.Fprintf(writer, "%s\n", line)
	}
	require.NoError(t, writer.Flush())
	if path != "" {
		require.NoError(t, os.WriteFile(path, buffer.Bytes(), 0o644))
		return
	}
	want, err := os.ReadFile(defaultFile)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, buffer.Bytes()),
		"recording differs; rerun with STAKING_TRACE=%s STAKING_STEPS=250 STAKING_SEED=1", defaultFile)
}
