package keeper

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// stakingWorld is one chain state with its own staking keeper, whose hooks are
// recorded.
type stakingWorld struct {
	ctx    sdk.Context
	k      TestKeepers
	key    storetypes.StoreKey
	keeper *stakingkeeper.Keeper
	server stakingtypes.MsgServer
	// slashing stands in for the x-slashing contract: only its address counts.
	slashing sdk.AccAddress
	hooks    *hookLog
}

// hookLog lists every hook. Like distribution, it emits an event only for the
// hooks that pay rewards, so the events show whether those run in their place.
type hookLog struct{ calls []string }

func (l *hookLog) add(ctx sdk.Context, name, delegator, validator string) error {
	call := name + " " + delegator + "/" + validator
	l.calls = append(l.calls, call)
	if name == "before_delegation_shares_modified" || name == "after_validator_removed" {
		ctx.EventManager().EmitEvent(sdk.NewEvent("reward", sdk.NewAttribute("hook", call)))
	}
	return nil
}

// take returns the hooks since the last call.
func (l *hookLog) take() []string {
	calls := l.calls
	l.calls = nil
	return calls
}

// nativeHooks records the hooks that the contract also sends. No module acts on
// the others.
type nativeHooks struct {
	stakingtypes.MultiStakingHooks
	log *hookLog
}

func (h nativeHooks) AfterValidatorCreated(ctx sdk.Context, val sdk.ValAddress) error {
	return h.log.add(ctx, "after_validator_created", "", val.String())
}

func (h nativeHooks) AfterValidatorRemoved(ctx sdk.Context, _ sdk.ConsAddress, val sdk.ValAddress) error {
	return h.log.add(ctx, "after_validator_removed", "", val.String())
}

func (h nativeHooks) AfterValidatorBonded(ctx sdk.Context, _ sdk.ConsAddress, val sdk.ValAddress) error {
	return h.log.add(ctx, "after_validator_bonded", "", val.String())
}

func (h nativeHooks) BeforeDelegationCreated(ctx sdk.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	return h.log.add(ctx, "before_delegation_created", del.String(), val.String())
}

func (h nativeHooks) BeforeDelegationSharesModified(ctx sdk.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	return h.log.add(ctx, "before_delegation_shares_modified", del.String(), val.String())
}

func (h nativeHooks) AfterDelegationModified(ctx sdk.Context, del sdk.AccAddress, val sdk.ValAddress) error {
	return h.log.add(ctx, "after_delegation_modified", del.String(), val.String())
}

func (h nativeHooks) BeforeValidatorSlashed(ctx sdk.Context, val sdk.ValAddress, _ sdk.Dec) error {
	return h.log.add(ctx, "before_validator_slashed", "", val.String())
}

func (l *hookLog) contractHooks(ctx sdk.Context, hooks []json.RawMessage) error {
	for _, hook := range hooks {
		if err := l.contractHook(ctx, hook); err != nil {
			return err
		}
	}
	return nil
}

func (l *hookLog) contractHook(ctx sdk.Context, raw json.RawMessage) error {
	var hook map[string]struct {
		Delegator string          `json:"delegator"`
		Validator json.RawMessage `json:"validator"`
	}
	if err := json.Unmarshal(raw, &hook); err != nil {
		return err
	}
	for name, body := range hook {
		// The validator is an address, or its stake with the address inside.
		var validator string
		if json.Unmarshal(body.Validator, &validator) != nil {
			var stake struct {
				Operator string `json:"operator"`
			}
			if err := json.Unmarshal(body.Validator, &stake); err != nil {
				return err
			}
			validator = stake.Operator
		}
		if err := l.add(ctx, name, body.Delegator, validator); err != nil {
			return err
		}
	}
	return nil
}

func newStakingWorld(t *testing.T) *stakingWorld {
	w := &stakingWorld{hooks: &hookLog{}}
	var host *XHost
	router := &XQueryRouter{}
	w.ctx, w.k = CreateTestInput(t, false, AvailableCapabilities,
		WithMessageHandlerDecorator(func(old Messenger) Messenger {
			host = NewXHost(old, nil, nil, nil, map[string]XRoleHandler{
				stakingkeeper.ContractRole: func(ctx sdk.Context, raw json.RawMessage) ([]byte, error) {
					return w.keeper.HandleContractMessage(ctx, raw)
				},
			})
			return host
		}),
		WithQueryHandlerDecorator(func(old WasmVMQueryHandler) WasmVMQueryHandler {
			router.next = old
			return router
		}),
	)
	router.keeper = w.k.WasmKeeper
	host.keeper, host.bank, host.accounts = w.k.WasmKeeper, w.k.BankKeeper, w.k.AccountKeeper
	w.key = w.k.MultiStore.(interface {
		StoreKeysByName() map[string]storetypes.StoreKey
	}).StoreKeysByName()[stakingtypes.StoreKey]
	w.keeper = stakingkeeper.NewKeeper(
		w.k.EncodingConfig.Codec, w.key, w.k.AccountKeeper, w.k.BankKeeper,
		w.k.StakingKeeper.GetAuthority(),
	)
	w.keeper.SetHooks(nativeHooks{log: w.hooks})
	w.keeper.BindContract(w.k.WasmKeeper, w.k.WasmStoreKey, w.hooks.contractHooks)
	w.server = stakingkeeper.NewMsgServerImpl(w.keeper)
	return w
}

// notKept are the records that only the Go module writes: the unbonding index
// and type, and the validator updates.
func notKept(key []byte) bool {
	return key[0] == stakingtypes.UnbondingIndexKey[0] || key[0] == stakingtypes.UnbondingTypeKey[0] ||
		key[0] == stakingtypes.ValidatorUpdatesKey[0]
}

func (w *stakingWorld) contractStore(addr sdk.AccAddress) sdk.KVStore {
	return prefix.NewStore(w.ctx.KVStore(w.k.WasmStoreKey), types.GetContractStorePrefix(addr))
}

// activate copies the native records into a new instance and registers it.
func (w *stakingWorld) activate(t *testing.T, code []byte) {
	creator := RandomAccountAddress(t)
	codeID, _, err := w.k.ContractKeeper.Create(w.ctx, creator, code, nil)
	require.NoError(t, err)
	p := w.keeper.GetParams(w.ctx)
	init, err := json.Marshal(map[string]any{"params": map[string]any{
		"unbonding_time": fmt.Sprint(int64(p.UnbondingTime)), "max_validators": p.MaxValidators,
		"max_entries": p.MaxEntries, "historical_entries": p.HistoricalEntries,
		"bond_denom": p.BondDenom, "min_commission_rate": p.MinCommissionRate.String(),
	}})
	require.NoError(t, err)
	addr, _, err := w.k.ContractKeeper.Instantiate(w.ctx, codeID, creator, nil, init, "x-staking", nil)
	require.NoError(t, err)
	native, contract := w.ctx.KVStore(w.key), w.contractStore(addr)
	require.Equal(t, native.Get(stakingtypes.ParamsKey), contract.Get(stakingtypes.ParamsKey))
	iter := native.Iterator(nil, nil)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		if !notKept(iter.Key()) {
			contract.Set(iter.Key(), iter.Value())
		}
	}
	require.NoError(t, w.k.WasmKeeper.RegisterXContract(w.ctx, stakingkeeper.ContractRole, addr))
	w.slashing, _, err = w.k.ContractKeeper.Instantiate(w.ctx, codeID, creator, nil, init, "x-slashing", nil)
	require.NoError(t, err)
	require.NoError(t, w.k.WasmKeeper.RegisterXContract(w.ctx, "x/slashing", w.slashing))
}

// records returns the staking state, with the empty index values of Go read as
// the byte that the contract writes.
func (w *stakingWorld) records() map[string]string {
	store := sdk.KVStore(w.ctx.KVStore(w.key))
	if addr, active := w.k.WasmKeeper.XContract(w.ctx, stakingkeeper.ContractRole); active {
		store = w.contractStore(addr)
	}
	out := map[string]string{}
	iter := store.Iterator(nil, nil)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		if notKept(iter.Key()) {
			continue
		}
		value := iter.Value()
		if len(value) == 0 {
			value = []byte{1}
		}
		out[fmt.Sprintf("%x", iter.Key())] = fmt.Sprintf("%x", value)
	}
	return out
}

// punish slashes and jails a validator, or unjails it if it is jailed, the way
// the slashing module or its contract does.
type punish struct {
	val              stakingtypes.Validator
	infractionHeight int64
	power            int64
	fraction         sdk.Dec
	// throughGo uses the Go staking keeper on both chains, as a Go slashing
	// module would.
	throughGo bool
}

func (p punish) run(ctx sdk.Context, w *stakingWorld) (burned any, err error) {
	cons, err := p.val.GetConsAddr()
	if err != nil {
		return nil, err
	}
	if w.slashing == nil || p.throughGo {
		// The module panics when a slash cannot continue.
		defer func() {
			if failure := recover(); failure != nil {
				err = fmt.Errorf("%v", failure)
			}
		}()
		if p.val.Jailed {
			w.keeper.Unjail(ctx, cons)
			return "", nil
		}
		amount := w.keeper.Slash(ctx, cons, p.infractionHeight, p.power, p.fraction)
		if !w.keeper.Validator(ctx, p.val.GetOperator()).IsJailed() {
			w.keeper.Jail(ctx, cons)
		}
		return amount.String(), nil
	}
	msg := map[string]any{"unjail": map[string]any{"consensus_address": cons.Bytes()}}
	if !p.val.Jailed {
		msg = map[string]any{"slash": map[string]any{
			"consensus_address": cons.Bytes(), "infraction_height": fmt.Sprint(p.infractionHeight),
			"power": fmt.Sprint(p.power), "fraction": p.fraction.String(), "jail": true,
		}}
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	addr, _ := w.k.WasmKeeper.XContract(ctx, stakingkeeper.ContractRole)
	data, err := w.k.ContractKeeper.Execute(ctx, addr, w.slashing, raw, nil)
	if err != nil {
		return nil, err
	}
	return strings.Trim(string(data), `"`), nil
}

// comparePunish checks one punishment. Failures only need to agree that they
// are failures, since either one stops the block. The Wasm module adds events
// of its own and drops "message" events.
func comparePunish(t *testing.T, worlds []*stakingWorld, p punish, at string) string {
	var results [2]stakingResult
	for i, w := range worlds {
		result := w.send(func(ctx sdk.Context) (any, error) { return p.run(ctx, w) })
		results[i].response = result.response
		// A jail on its own reaches the contract as a slash of nothing, which
		// has one more hook.
		if !p.throughGo {
			results[i].hooks = result.hooks
		}
		if result.code != 0 {
			results[i].code = 1
		}
		for _, event := range result.events {
			switch event.Type {
			case "message", "execute", "wasm":
			default:
				results[i].events = append(results[i].events, event)
			}
		}
	}
	require.Equal(t, results[0], results[1], "%s punish %+v", at, p)
	return fmt.Sprintf("punish jailed=%t throughGo=%t code %d", p.val.Jailed, p.throughGo, results[0].code)
}

type stakingResult struct {
	response  any
	codespace string
	code      uint32
	log       string
	hooks     []string
	events    []sdk.Event
}

// send runs one message like a transaction: a failure leaves no trace.
func (w *stakingWorld) send(run func(ctx sdk.Context) (any, error)) (r stakingResult) {
	cache, commit := w.ctx.WithEventManager(sdk.NewEventManager()).CacheContext()
	response, err := run(cache)
	if err != nil {
		// A failed call may stop at another hook. It leaves no trace.
		w.hooks.take()
		r.codespace, r.code, r.log = sdkioerrors.ABCIInfo(err, false)
		// Errors of an effect name the path through the Wasm module. The log
		// is not part of the block results hash.
		r.log = strings.TrimPrefix(r.log, "dispatch: submessages: ")
		return r
	}
	commit()
	return stakingResult{response: response, hooks: w.hooks.take(), events: cache.EventManager().Events()}
}

// TestStakingContractMatchesModule sends random messages to two chains and
// moves one of them to the x-staking contract on the way. Build the contract
// with `cargo +1.86.0 build --release --lib --target wasm32-unknown-unknown
// -p x-staking` and `bunx --package binaryen@116 wasm-opt -Os`, then set
// X_STAKING_WASM to its path.
func TestStakingContractMatchesModule(t *testing.T) {
	path := os.Getenv("X_STAKING_WASM")
	if path == "" {
		t.Skip("X_STAKING_WASM is not set")
	}
	code, err := os.ReadFile(path)
	require.NoError(t, err)
	for seed := int64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { compareStaking(t, code, seed) })
	}
}

func compareStaking(t *testing.T, code []byte, seed int64) {
	r := rand.New(rand.NewSource(seed))
	native, moved := newStakingWorld(t), newStakingWorld(t)
	worlds := []*stakingWorld{native, moved}

	accounts := make([]sdk.AccAddress, 6)
	pubkeys := make([]*ed25519.PubKey, len(accounts))
	for i := range accounts {
		accounts[i] = make([]byte, 20)
		r.Read(accounts[i])
		pubkeys[i] = ed25519.GenPrivKeyFromSecret(accounts[i]).PubKey().(*ed25519.PubKey)
	}
	for _, w := range worlds {
		params := w.keeper.GetParams(w.ctx)
		params.UnbondingTime, params.MaxValidators, params.MaxEntries = 20*time.Second, 3, 3
		require.NoError(t, w.keeper.SetParams(w.ctx, params))
		for _, account := range accounts {
			w.k.Faucet.Fund(w.ctx, account, sdk.NewInt64Coin("stake", 40_000_000))
		}
	}

	const steps, switchAt = 400, 120
	kinds := map[string]int{}
	now := native.ctx.BlockTime()
	for step := range steps {
		if step == switchAt {
			moved.activate(t, code)
		}
		at := fmt.Sprintf("step %d", step)
		now = now.Add(time.Duration(r.Int63n(int64(4 * time.Second))))
		for _, w := range worlds {
			w.ctx = w.ctx.WithBlockHeight(w.ctx.BlockHeight() + 1).WithBlockTime(now)
		}

		if validators := native.keeper.GetAllValidators(native.ctx); len(validators) > 0 && r.Intn(6) == 0 {
			val := validators[r.Intn(len(validators))]
			// The slashing module never slashes an unbonded validator.
			if val.Jailed || !val.IsUnbonded() {
				kinds[comparePunish(t, worlds, punish{
					val, native.ctx.BlockHeight() - r.Int63n(8), 1 + r.Int63n(20), sdk.NewDecWithPrec(1+r.Int63n(40), 2), r.Intn(2) == 0,
				}, at)]++
			}
		} else {
			msg := randomStakingMsg(r, native, accounts, pubkeys)
			kinds[fmt.Sprintf("%T code %d", msg, compareMsg(t, worlds, msg, at).code)]++
		}

		compareEndBlock(t, worlds, at)
		require.Equal(t, native.records(), moved.records(), at)
		for _, account := range append(accounts,
			native.k.AccountKeeper.GetModuleAddress(stakingtypes.BondedPoolName),
			native.k.AccountKeeper.GetModuleAddress(stakingtypes.NotBondedPoolName)) {
			require.Equal(t, native.k.BankKeeper.GetAllBalances(native.ctx, account),
				moved.k.BankKeeper.GetAllBalances(moved.ctx, account), at)
		}
		if step%20 == 0 {
			require.Equal(t, stakingQueries(t, native, accounts), stakingQueries(t, moved, accounts), at)
		}
	}
	t.Log(kinds)
	require.Equal(t, native.keeper.ExportGenesis(native.ctx), moved.keeper.ExportGenesis(moved.ctx))
	require.Panics(t, func() { moved.keeper.SetLastTotalPower(moved.ctx, sdkmath.OneInt()) })
}

// compareMsg sends one message to every chain and returns the module's result.
func compareMsg(t *testing.T, worlds []*stakingWorld, msg sdk.Msg, at string) stakingResult {
	var results [2]stakingResult
	for i, w := range worlds {
		results[i] = w.send(func(ctx sdk.Context) (any, error) { return deliverStaking(ctx, w.server, msg) })
	}
	require.Equal(t, results[0], results[1], "%s %T", at, msg)
	return results[0]
}

// compareEndBlock ends the block on every chain and returns the module's events.
func compareEndBlock(t *testing.T, worlds []*stakingWorld, at string) []sdk.Event {
	var results [2][]any
	for i, w := range worlds {
		ctx := w.ctx.WithEventManager(sdk.NewEventManager())
		results[i] = []any{w.keeper.BlockValidatorUpdates(ctx), []sdk.Event(ctx.EventManager().Events()), w.hooks.take()}
	}
	require.Equal(t, results[0], results[1], "%s end block", at)
	return results[0][1].([]sdk.Event)
}

// TestStakingContractRewardOrder covers the two cases where a hook pays rewards
// after coins have moved. Random messages rarely reach them.
func TestStakingContractRewardOrder(t *testing.T) {
	path := os.Getenv("X_STAKING_WASM")
	if path == "" {
		t.Skip("X_STAKING_WASM is not set")
	}
	code, err := os.ReadFile(path)
	require.NoError(t, err)

	worlds := []*stakingWorld{newStakingWorld(t), newStakingWorld(t)}
	native := worlds[0]
	accounts := make([]sdk.AccAddress, 4)
	now := native.ctx.BlockTime()
	next := func(wait time.Duration) {
		now = now.Add(wait)
		for _, w := range worlds {
			w.ctx = w.ctx.WithBlockHeight(w.ctx.BlockHeight() + 1).WithBlockTime(now)
		}
	}
	for i := range accounts {
		accounts[i] = DeterministicAccountAddress(t, byte(i+1))
	}
	for _, w := range worlds {
		params := w.keeper.GetParams(w.ctx)
		params.UnbondingTime = 20 * time.Second
		require.NoError(t, w.keeper.SetParams(w.ctx, params))
		for _, account := range accounts {
			w.k.Faucet.Fund(w.ctx, account, sdk.NewInt64Coin("stake", 40_000_000))
		}
	}
	worlds[1].activate(t, code)

	coin := func(amount int64) sdk.Coin { return sdk.NewInt64Coin("stake", amount) }
	send := func(msg sdk.Msg) {
		result := compareMsg(t, worlds, msg, "setup")
		require.Zero(t, result.code, result.log)
	}
	create := func(account sdk.AccAddress) {
		msg, err := stakingtypes.NewMsgCreateValidator(sdk.ValAddress(account),
			ed25519.GenPrivKeyFromSecret(account).PubKey(), coin(10_000_000),
			stakingtypes.NewDescription("moniker", "", "", "", ""),
			stakingtypes.NewCommissionRates(sdk.ZeroDec(), sdk.OneDec(), sdk.OneDec()), sdkmath.OneInt())
		require.NoError(t, err)
		send(msg)
	}
	// rewardAfterCoins requires a reward that follows a movement of coins.
	rewardAfterCoins := func(events []sdk.Event) {
		coins := slices.IndexFunc(events, func(e sdk.Event) bool { return e.Type == "coin_spent" })
		last := -1
		for i, event := range events {
			if event.Type == "reward" {
				last = i
			}
		}
		require.True(t, coins >= 0 && last > coins, "%v", events)
	}
	user, a, b := accounts[0], sdk.ValAddress(accounts[1]), sdk.ValAddress(accounts[2])

	create(accounts[1])
	create(accounts[2])
	send(stakingtypes.NewMsgDelegate(user, a, coin(5_000_000)))
	compareEndBlock(t, worlds, "bond")

	// A slash burns the unbonding stake, then takes shares from the stake that
	// moved to the other validator.
	next(time.Second)
	fault := native.ctx.BlockHeight()
	send(stakingtypes.NewMsgUndelegate(user, a, coin(1_000_000)))
	send(stakingtypes.NewMsgBeginRedelegate(user, a, b, coin(2_000_000)))
	compareEndBlock(t, worlds, "move stake")
	next(time.Second)
	val, found := native.keeper.GetValidator(native.ctx, a)
	require.True(t, found)
	slash := punish{val: val, infractionHeight: fault, power: 15, fraction: sdk.NewDecWithPrec(1, 1)}
	probe, _ := native.ctx.CacheContext()
	probe = probe.WithEventManager(sdk.NewEventManager())
	_, err = slash.run(probe, native)
	require.NoError(t, err)
	native.hooks.take()
	rewardAfterCoins(probe.EventManager().Events())
	comparePunish(t, worlds, slash, "slash")
	compareEndBlock(t, worlds, "slash")

	// A new validator bonds in the block that removes an empty one.
	next(time.Second)
	for _, account := range []sdk.AccAddress{user, accounts[2]} {
		del, found := native.keeper.GetDelegation(native.ctx, account, b)
		require.True(t, found)
		val, found := native.keeper.GetValidator(native.ctx, b)
		require.True(t, found)
		send(stakingtypes.NewMsgUndelegate(account, b,
			sdk.NewCoin("stake", val.TokensFromShares(del.Shares).TruncateInt())))
	}
	compareEndBlock(t, worlds, "leave the set")
	next(20 * time.Second)
	create(accounts[3])
	rewardAfterCoins(compareEndBlock(t, worlds, "remove"))
	_, found = native.keeper.GetValidator(native.ctx, b)
	require.False(t, found)
	require.Equal(t, native.records(), worlds[1].records())
}

func randomStakingMsg(
	r *rand.Rand, w *stakingWorld, accounts []sdk.AccAddress, pubkeys []*ed25519.PubKey,
) sdk.Msg {
	i := r.Intn(len(accounts))
	account := accounts[i]
	operator := sdk.ValAddress(accounts[r.Intn(len(accounts))])
	other := sdk.ValAddress(accounts[r.Intn(len(accounts))])
	denom := "stake"
	if r.Intn(25) == 0 {
		denom = "other"
	}
	coin := sdk.NewInt64Coin(denom, 1+r.Int63n(9_000_000))
	switch roll := r.Intn(20); {
	case roll < 4:
		rate := sdk.NewDecWithPrec(r.Int63n(12), 1)
		msg, err := stakingtypes.NewMsgCreateValidator(sdk.ValAddress(account), pubkeys[r.Intn(len(pubkeys))], coin,
			stakingtypes.NewDescription("moniker", "", "https://example.com", "", ""),
			stakingtypes.NewCommissionRates(rate, sdk.OneDec(), sdk.NewDecWithPrec(1, 1)),
			sdkmath.NewInt(1+r.Int63n(1_000_000)))
		if err != nil {
			panic(err)
		}
		return msg
	case roll < 6:
		msg := stakingtypes.NewMsgEditValidator(sdk.ValAddress(account),
			stakingtypes.NewDescription("[do-not-modify]", "id", "", "", "details"), nil, nil)
		if r.Intn(2) == 0 {
			rate := sdk.NewDecWithPrec(r.Int63n(12), 1)
			msg.CommissionRate = &rate
		}
		if r.Intn(2) == 0 {
			least := sdkmath.NewInt(r.Int63n(3_000_000))
			msg.MinSelfDelegation = &least
		}
		return msg
	case roll < 11:
		msg := stakingtypes.NewMsgDelegate(account, operator, coin)
		return msg
	case roll < 14:
		msg := stakingtypes.NewMsgUndelegate(account, operator, coin)
		return msg
	case roll < 17:
		msg := stakingtypes.NewMsgBeginRedelegate(account, operator, other, coin)
		return msg
	case roll < 19:
		msg := &stakingtypes.MsgCancelUnbondingDelegation{
			DelegatorAddress: account.String(), ValidatorAddress: operator.String(), Amount: coin, CreationHeight: 1,
		}
		// Aim at a real entry when there is one.
		w.keeper.IterateUnbondingDelegations(w.ctx, func(_ int64, ubd stakingtypes.UnbondingDelegation) bool {
			entry := ubd.Entries[0]
			msg.DelegatorAddress, msg.ValidatorAddress, msg.CreationHeight = ubd.DelegatorAddress, ubd.ValidatorAddress, entry.CreationHeight
			if entry.Balance.IsPositive() && r.Intn(2) == 0 {
				msg.Amount = sdk.NewCoin(denom, entry.Balance)
			}
			return r.Intn(2) == 0
		})
		return msg
	default:
		msg := &stakingtypes.MsgUpdateParams{Authority: w.keeper.GetAuthority(), Params: w.keeper.GetParams(w.ctx)}
		msg.Params.MaxValidators = uint32(r.Intn(5))
		if r.Intn(4) == 0 {
			msg.Authority = account.String()
		}
		return msg
	}
}

func deliverStaking(ctx sdk.Context, s stakingtypes.MsgServer, msg sdk.Msg) (any, error) {
	// A transaction checks this before any message runs.
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}
	switch msg := msg.(type) {
	case *stakingtypes.MsgCreateValidator:
		return s.CreateValidator(ctx, msg)
	case *stakingtypes.MsgEditValidator:
		return s.EditValidator(ctx, msg)
	case *stakingtypes.MsgDelegate:
		return s.Delegate(ctx, msg)
	case *stakingtypes.MsgUndelegate:
		return s.Undelegate(ctx, msg)
	case *stakingtypes.MsgBeginRedelegate:
		return s.BeginRedelegate(ctx, msg)
	case *stakingtypes.MsgCancelUnbondingDelegation:
		return s.CancelUnbondingDelegation(ctx, msg)
	default:
		return s.UpdateParams(ctx, msg.(*stakingtypes.MsgUpdateParams))
	}
}

// stakingQueries answers the gRPC queries that read each kind of record.
func stakingQueries(t *testing.T, w *stakingWorld, accounts []sdk.AccAddress) (out []any) {
	q := stakingkeeper.Querier{Keeper: w.keeper}
	add := func(response any, err error) {
		text := ""
		if err != nil {
			text = err.Error()
		}
		out = append(out, response, text)
	}
	add(q.Validators(w.ctx, &stakingtypes.QueryValidatorsRequest{}))
	add(q.Pool(w.ctx, &stakingtypes.QueryPoolRequest{}))
	add(q.Params(w.ctx, &stakingtypes.QueryParamsRequest{}))
	for _, account := range accounts {
		del, val := account.String(), sdk.ValAddress(account).String()
		add(q.ValidatorDelegations(w.ctx, &stakingtypes.QueryValidatorDelegationsRequest{ValidatorAddr: val}))
		add(q.ValidatorUnbondingDelegations(w.ctx, &stakingtypes.QueryValidatorUnbondingDelegationsRequest{ValidatorAddr: val}))
		add(q.DelegatorDelegations(w.ctx, &stakingtypes.QueryDelegatorDelegationsRequest{DelegatorAddr: del}))
		add(q.DelegatorUnbondingDelegations(w.ctx, &stakingtypes.QueryDelegatorUnbondingDelegationsRequest{DelegatorAddr: del}))
		add(q.DelegatorValidators(w.ctx, &stakingtypes.QueryDelegatorValidatorsRequest{DelegatorAddr: del}))
		add(q.Redelegations(w.ctx, &stakingtypes.QueryRedelegationsRequest{DelegatorAddr: del}))
		add(q.Redelegations(w.ctx, &stakingtypes.QueryRedelegationsRequest{SrcValidatorAddr: val}))
	}
	return out
}
