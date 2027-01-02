package keeper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	sdkmath "cosmossdk.io/math"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ContractRole is the x/wasm role of the x-staking contract. Once an instance
// is registered it owns the module's state: this keeper passes messages and
// block ends to it, and reads its records.
//
// Staking, slashing and distribution must be registered in the same upgrade.
const ContractRole = "x/staking"

// slashingRole is the contract that may slash and unjail.
const slashingRole = "x/slashing"

// ContractHost is the part of the x/wasm keeper that runs the contract.
type ContractHost interface {
	XContract(ctx sdk.Context, role string) (sdk.AccAddress, bool)
	Sudo(ctx sdk.Context, contract sdk.AccAddress, msg []byte) ([]byte, error)
	// ExecuteXWithSigner runs the role's contract for an account whose
	// signature was checked.
	ExecuteXWithSigner(ctx sdk.Context, role string, signer sdk.AccAddress, msg []byte, funds sdk.Coins) ([]byte, error)
}

// ContractHooks receives staking hooks as the contract wrote them, in order. One
// contract call can need more than one batch; see batchHooks.
type ContractHooks func(ctx sdk.Context, hooks []json.RawMessage) error

// contractBinding is shared by every copy of the keeper, because the Wasm
// keeper is built after the copies are handed out.
type contractBinding struct {
	host     ContractHost
	storeKey storetypes.StoreKey
	hooks    []ContractHooks
}

// BindContract connects the keeper to the Wasm keeper, its store key and the
// modules that act on staking hooks, in order. Nothing changes until an upgrade
// registers an instance for [ContractRole].
func (k Keeper) BindContract(host ContractHost, storeKey storetypes.StoreKey, hooks ...ContractHooks) {
	*k.contract = contractBinding{host, storeKey, hooks}
}

// contractAddr returns the active contract. The lookup charges no gas, so
// transactions cost the same as before until activation.
func (k Keeper) contractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	if k.contract.host == nil {
		return nil, false
	}
	return k.contract.host.XContract(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), ContractRole)
}

// store holds the staking records. The contract keeps the module's own keys and
// values, so every read in this package also works on the contract's store.
func (k Keeper) store(ctx sdk.Context) sdk.KVStore {
	addr, active := k.contractAddr(ctx)
	if !active {
		return ctx.KVStore(k.storeKey)
	}
	return readOnlyStore{prefix.NewStore(
		ctx.KVStore(k.contract.storeKey), wasmtypes.GetContractStorePrefix(addr),
	)}
}

// readOnlyStore stops native code from changing state the contract owns.
type readOnlyStore struct{ sdk.KVStore }

func (readOnlyStore) Set(_, _ []byte) { panic("x/staking state belongs to its contract") }

func (readOnlyStore) Delete(_ []byte) { panic("x/staking state belongs to its contract") }

type obj = map[string]any

type contractCallKey struct{}

// jailOnlyKey marks a jail that the contract sees as a slash of nothing.
type jailOnlyKey struct{}

// contractCall is what the effects of a call need to know about it.
type contractCall struct {
	// signer is nil in a host call.
	signer sdk.AccAddress
	events *sdk.EventManager
}

// callContract runs one contract call. A nil signer means a host call. It emits
// what the effects emit, in order, and drops the events of the Wasm module. The
// contract asks for no replies, so an effect that fails also fails the call, and
// none of its events remain.
func (k Keeper) callContract(ctx sdk.Context, addr, signer sdk.AccAddress, msg obj) (data []byte, err error) {
	bz, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	events := sdk.NewEventManager()
	call := ctx.WithEventManager(sdk.NewEventManager()).
		WithValue(contractCallKey{}, contractCall{signer, events})
	if signer == nil {
		data, err = k.contract.host.Sudo(call, addr, bz)
	} else {
		data, err = k.contract.host.ExecuteXWithSigner(call, ContractRole, signer, bz, nil)
	}
	if err != nil {
		return nil, moduleError(err)
	}
	ctx.EventManager().EmitEvents(events.Events())
	return data, nil
}

var contractErrorText = regexp.MustCompile(`(?s)^(staking|sdk)/(\d+): (.*)$`)

// moduleError restores the registered error that the contract reports as text,
// so clients keep the same codespace, code and message.
func moduleError(err error) error {
	if !errors.Is(err, wasmtypes.ErrExecuteFailed) {
		return err
	}
	text := strings.TrimSuffix(err.Error(), ": "+wasmtypes.ErrExecuteFailed.Error())
	match := contractErrorText.FindStringSubmatch(text)
	if match == nil {
		return err
	}
	code, parseErr := strconv.ParseUint(match[2], 10, 32)
	if parseErr != nil {
		return err
	}
	registered := errors.Unwrap(sdkerrors.ABCIError(match[1], uint32(code), ""))
	detail := strings.TrimSuffix(match[3], registered.Error())
	if detail == "" {
		return registered
	}
	return sdkerrors.Wrap(registered, strings.TrimSuffix(detail, ": "))
}

// contractEndBlock returns the validator updates for consensus. Like the native
// module, it panics on failure, because the block cannot continue.
func (k Keeper) contractEndBlock(ctx sdk.Context, addr sdk.AccAddress) []abci.ValidatorUpdate {
	data, err := k.callContract(ctx, addr, nil, obj{"end_block": obj{}})
	if err != nil {
		panic(fmt.Errorf("x-staking end block: %w", err))
	}
	var updates types.ValidatorUpdates
	k.cdc.MustUnmarshal(data, &updates)
	return updates.Updates
}

// executeSlashing runs a message that the contract accepts only from the
// slashing contract. The native slashing and evidence modules stop when that
// contract takes over, so this serves other callers of the keeper. Like the
// native methods, it panics on failure.
func (k Keeper) executeSlashing(ctx sdk.Context, addr sdk.AccAddress, msg obj) []byte {
	slashing, active := k.contract.host.XContract(ctx, slashingRole)
	if !active {
		panic(fmt.Sprintf("%s is active without %s", ContractRole, slashingRole))
	}
	data, err := k.callContract(ctx, addr, slashing, msg)
	if err != nil {
		panic(fmt.Errorf("x-staking slashing: %w", err))
	}
	return data
}

func (k Keeper) contractSlash(
	ctx sdk.Context, addr sdk.AccAddress, consAddr sdk.ConsAddress, infractionHeight, power int64, fraction sdk.Dec, jail bool,
) sdkmath.Int {
	data := k.executeSlashing(ctx, addr, obj{"slash": obj{
		"consensus_address": consAddr.Bytes(),
		"infraction_height": strconv.FormatInt(infractionHeight, 10),
		"power":             strconv.FormatInt(power, 10),
		"fraction":          fraction.String(),
		"jail":              jail,
	}})
	var burned sdkmath.Int
	if err := json.Unmarshal(data, &burned); err != nil {
		panic(fmt.Errorf("x-staking slash reply: %w", err))
	}
	return burned
}

// contractCoin is one coin in a contract message.
type contractCoin struct {
	Denom  string `json:"denom"`
	Amount string `json:"amount"`
}

func newContractCoin(coin sdk.Coin) contractCoin {
	return contractCoin{coin.Denom, coin.Amount.String()}
}

func (c contractCoin) coins() (sdk.Coins, error) {
	amount, ok := sdk.NewIntFromString(c.Amount)
	if !ok {
		return nil, sdkerrors.ErrInvalidCoins.Wrapf("amount %q", c.Amount)
	}
	coin := sdk.Coin{Denom: c.Denom, Amount: amount}
	if err := coin.Validate(); err != nil {
		return nil, err
	}
	return sdk.NewCoins(coin), nil
}

// contractEffect is one step the contract asks for. Exactly one field is set.
type contractEffect struct {
	DelegateCoins *struct {
		Delegator string       `json:"delegator"`
		Pool      string       `json:"pool"`
		Amount    contractCoin `json:"amount"`
	} `json:"delegate_coins"`
	UndelegateCoins *struct {
		Delegator string       `json:"delegator"`
		Amount    contractCoin `json:"amount"`
	} `json:"undelegate_coins"`
	MovePool *struct {
		To     string       `json:"to"`
		Amount contractCoin `json:"amount"`
	} `json:"move_pool"`
	Burn *struct {
		Pool   string       `json:"pool"`
		Amount contractCoin `json:"amount"`
	} `json:"burn"`
	Hook  json.RawMessage `json:"hook"`
	Event *struct {
		Type       string      `json:"type"`
		Attributes [][2]string `json:"attributes"`
	} `json:"event"`
}

// HandleContractMessage applies the contract's `{"staking": [effect, ...]}` in
// order. Register it with the Wasm keeper as the message handler of
// [ContractRole], which guarantees that no other contract reaches it.
func (k Keeper) HandleContractMessage(ctx sdk.Context, raw json.RawMessage) ([]byte, error) {
	var msg struct {
		Staking []contractEffect `json:"staking"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&msg); err != nil {
		return nil, sdkerrors.ErrInvalidRequest.Wrapf("x-staking effects: %s", err)
	}
	// Calls that do not come through this keeper, such as a slash by the
	// slashing contract, return their events to the Wasm module.
	call, _ := ctx.Value(contractCallKey{}).(contractCall)
	if call.events != nil {
		ctx = ctx.WithEventManager(call.events)
	}
	for _, effect := range msg.Staking {
		if effect.count() != 1 {
			return nil, sdkerrors.ErrInvalidRequest.Wrap("an x-staking effect needs exactly one step")
		}
	}
	jailOnly := ctx.Value(jailOnlyKey{}) != nil
	for _, step := range batchHooks(msg.Staking) {
		if jailOnly && step.hooks != nil {
			continue // Its only hook reports the slash, and nothing was slashed.
		}
		if step.hooks == nil {
			if err := k.applyEffect(ctx, call.signer, step.effect); err != nil {
				return nil, err
			}
			continue
		}
		for _, run := range k.contract.hooks {
			if err := run(ctx, step.hooks); err != nil {
				return nil, err
			}
		}
	}
	return nil, nil
}

// effectStep is a batch of hooks, or one other effect.
type effectStep struct {
	hooks  []json.RawMessage
	effect contractEffect
}

// batchHooks groups hooks to save contract calls, and keeps every event where
// the native module emits it. A hook that pays rewards starts a new batch when
// other effects come before it. The rest emit nothing and carry their own
// staking values, so they join the batch before them.
func batchHooks(effects []contractEffect) (steps []effectStep) {
	last := -1
	for _, effect := range effects {
		switch {
		case effect.Hook == nil:
			steps = append(steps, effectStep{effect: effect})
		case last >= 0 && (last == len(steps)-1 || !paysRewards(effect.Hook)):
			steps[last].hooks = append(steps[last].hooks, effect.Hook)
		default:
			last = len(steps)
			steps = append(steps, effectStep{hooks: []json.RawMessage{effect.Hook}})
		}
	}
	return steps
}

func paysRewards(hook json.RawMessage) bool {
	var body struct {
		SharesModified   json.RawMessage `json:"before_delegation_shares_modified"`
		ValidatorRemoved json.RawMessage `json:"after_validator_removed"`
	}
	// A hook that does not parse keeps its place, and its receiver reports it.
	return json.Unmarshal(hook, &body) != nil || body.SharesModified != nil || body.ValidatorRemoved != nil
}

func (e contractEffect) count() (n int) {
	for _, set := range []bool{
		e.DelegateCoins != nil, e.UndelegateCoins != nil, e.MovePool != nil,
		e.Burn != nil, e.Hook != nil, e.Event != nil,
	} {
		if set {
			n++
		}
	}
	return n
}

// applyEffect runs every step except hooks.
func (k Keeper) applyEffect(ctx sdk.Context, signer sdk.AccAddress, effect contractEffect) error {
	switch {
	case effect.DelegateCoins != nil:
		e := effect.DelegateCoins
		if _, err := otherPool(e.Pool); err != nil {
			return err
		}
		delegator, coins, err := parsePayment(e.Delegator, e.Amount)
		if err != nil {
			return err
		}
		// The contract may only take coins from the account that signed.
		if signer == nil || !delegator.Equals(signer) {
			return sdkerrors.ErrUnauthorized.Wrapf("%s did not sign this delegation", delegator)
		}
		return k.bankKeeper.DelegateCoinsFromAccountToModule(ctx, delegator, e.Pool, coins)
	case effect.UndelegateCoins != nil:
		delegator, coins, err := parsePayment(effect.UndelegateCoins.Delegator, effect.UndelegateCoins.Amount)
		if err != nil {
			return err
		}
		return k.bankKeeper.UndelegateCoinsFromModuleToAccount(ctx, types.NotBondedPoolName, delegator, coins)
	case effect.MovePool != nil:
		from, err := otherPool(effect.MovePool.To)
		if err != nil {
			return err
		}
		coins, err := effect.MovePool.Amount.coins()
		if err != nil {
			return err
		}
		return k.bankKeeper.SendCoinsFromModuleToModule(ctx, from, effect.MovePool.To, coins)
	case effect.Burn != nil:
		if _, err := otherPool(effect.Burn.Pool); err != nil {
			return err
		}
		coins, err := effect.Burn.Amount.coins()
		if err != nil {
			return err
		}
		return k.bankKeeper.BurnCoins(ctx, effect.Burn.Pool, coins)
	case effect.Event != nil:
		event := sdk.NewEvent(effect.Event.Type)
		for _, attribute := range effect.Event.Attributes {
			event = event.AppendAttributes(sdk.NewAttribute(attribute[0], attribute[1]))
		}
		ctx.EventManager().EmitEvent(event)
	}
	return nil
}

func parsePayment(address string, amount contractCoin) (sdk.AccAddress, sdk.Coins, error) {
	account, err := sdk.AccAddressFromBech32(address)
	if err != nil {
		return nil, nil, err
	}
	coins, err := amount.coins()
	return account, coins, err
}

// otherPool also refuses every module account that is not a staking pool.
func otherPool(pool string) (string, error) {
	switch pool {
	case types.BondedPoolName:
		return types.NotBondedPoolName, nil
	case types.NotBondedPoolName:
		return types.BondedPoolName, nil
	}
	return "", sdkerrors.ErrUnauthorized.Wrapf("%q is not a staking pool", pool)
}

// completionTime reads the reply of an undelegation or redelegation. A null
// time means it is already complete, which the module reports as the zero time.
func completionTime(data []byte) (time.Time, error) {
	var reply struct {
		CompletionTime *string `json:"completion_time"`
	}
	if err := json.Unmarshal(data, &reply); err != nil || reply.CompletionTime == nil {
		return time.Time{}, err
	}
	nanos, err := strconv.ParseInt(*reply.CompletionTime, 10, 64)
	return time.Unix(0, nanos).UTC(), err
}
