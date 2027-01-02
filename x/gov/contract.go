// Package gov serves the governance messages, queries and end blocker from the
// x-gov contract once an instance holds its role. Until then every call goes
// to the native keeper unchanged.
package gov

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"

	sdkioerrors "cosmossdk.io/errors"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	sdkgov "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov"
	govkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/keeper"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	v1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

const (
	// ContractRole is the Wasm registry role of the x-gov contract.
	ContractRole = "x/gov"
	stakingRole  = "x/staking"

	// callGasCap bounds calls from contexts with an infinite gas meter.
	callGasCap uint64 = 1_000_000_000
	// endBlockGasLimit bounds one end block step. It exceeds the contract's own
	// limit for a proposal's messages, so a costly proposal fails by itself.
	endBlockGasLimit uint64 = 1_000_000_000
)

// adapterAddr is the only account that may end a block in the contract.
var adapterAddr = authtypes.NewModuleAddress("x-gov-adapter")

// Keeper routes governance to the contract or to the native keeper.
type Keeper struct {
	native *govkeeper.Keeper
	bank   govtypes.BankKeeper
	wasm   *wasmkeeper.Keeper
	cdc    codec.Codec
	// storeKey is the native gov store, wasmKey holds the contract's state.
	storeKey, wasmKey storetypes.StoreKey
	code              func() []byte
}

// NewKeeper wraps the native keeper. code returns the x-gov Wasm binary.
func NewKeeper(
	cdc codec.Codec, native *govkeeper.Keeper, bank govtypes.BankKeeper,
	wasm *wasmkeeper.Keeper, storeKey, wasmKey storetypes.StoreKey, code func() []byte,
) Keeper {
	return Keeper{native, bank, wasm, cdc, storeKey, wasmKey, code}
}

// contractAddr finds the registered instance. The lookup is free, so it does
// not change the gas used while the native module is active.
func (k Keeper) contractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	return k.wasm.XContract(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), ContractRole)
}

func (k Keeper) contract(ctx sdk.Context) (xcontract.Contract[xcontract.None], error) {
	staking, ok := k.wasm.XContract(ctx, stakingRole)
	if !ok {
		return xcontract.Contract[xcontract.None]{}, fmt.Errorf("x-gov needs a registered %s contract", stakingRole)
	}
	return xcontract.Contract[xcontract.None]{
		Wasm:    k.wasm,
		Role:    ContractRole,
		Label:   "x-gov",
		Creator: adapterAddr,
		Code:    k.code(),
		Fields: []xcontract.Field{
			{Key: "adapter", Value: adapterAddr.String()},
			{Key: "gov_account", Value: k.native.GetAuthority()},
			{Key: "staking", Value: staking.String()},
		},
		Store: k.storeKey,
		LegacyPrefixes: [][]byte{
			govtypes.ProposalsKeyPrefix, govtypes.ActiveProposalQueuePrefix,
			govtypes.InactiveProposalQueuePrefix, govtypes.ProposalIDKey,
			govtypes.VotingPeriodProposalKeyPrefix, govtypes.DepositsKeyPrefix,
			govtypes.VotesKeyPrefix, govtypes.ParamsKey,
		},
		Records: k.records,
	}, nil
}

// ActivateContract moves the module's state into the contract during the
// enabling upgrade. The staking contract must be active first.
func (k Keeper) ActivateContract(ctx sdk.Context) error {
	contract, err := k.contract(ctx)
	if err != nil {
		return err
	}
	return contract.Activate(ctx)
}

// InitContract checks an instance restored by Wasm genesis against the
// module's genesis. It does nothing when the genesis has no instance.
func (k Keeper) InitContract(ctx sdk.Context) error {
	if _, active := k.contractAddr(ctx); !active {
		return nil
	}
	contract, err := k.contract(ctx)
	if err != nil {
		return err
	}
	return contract.Init(ctx, false)
}

// state is the contract's own store.
func (k Keeper) state(ctx sdk.Context, addr sdk.AccAddress) storetypes.KVStore {
	return prefix.NewStore(ctx.KVStore(k.wasmKey), wasmtypes.GetContractStorePrefix(addr))
}

func load[T any](store storetypes.KVStore, key []byte) (value T, found bool, err error) {
	bz := store.Get(key)
	if bz == nil {
		return value, false, nil
	}
	if err := json.Unmarshal(bz, &value); err != nil {
		return value, true, fmt.Errorf("decode x-gov record %q: %w", key, err)
	}
	return value, true, nil
}

// execute runs one contract action as sender, who pays for the gas used.
func (k Keeper) execute(ctx sdk.Context, sender sdk.AccAddress, limit uint64, action string, args any) error {
	msg, err := json.Marshal(map[string]any{action: args})
	if err != nil {
		return err
	}
	gas, err := k.wasm.ExecuteXCallback(ctx, ContractRole, sender, msg, limit,
		func(ctx sdk.Context, raw json.RawMessage) error {
			return k.apply(ctx, sender, raw)
		})
	ctx.GasMeter().ConsumeGas(gas, "x/gov contract")
	return err
}

// hostMsg mirrors HostMsg in the contract's src/msg.rs.
type hostMsg struct {
	CheckProposal *struct {
		ProposalID uint64 `json:"proposal_id"`
	} `json:"check_proposal"`
	ExecuteProposal *struct {
		ProposalID uint64 `json:"proposal_id"`
	} `json:"execute_proposal"`
	SendFromCaller *struct {
		From   string    `json:"from"`
		To     string    `json:"to"`
		Amount sdk.Coins `json:"amount"`
	} `json:"send_from_caller"`
	SendFromModule *struct {
		To     string    `json:"to"`
		Amount sdk.Coins `json:"amount"`
	} `json:"send_from_module"`
	BurnFromModule *struct {
		Amount sdk.Coins `json:"amount"`
	} `json:"burn_from_module"`
	EmitEvent *struct {
		Kind       string      `json:"kind"`
		Attributes [][2]string `json:"attributes"`
	} `json:"emit_event"`
}

// apply performs a native operation for the contract while it runs for sender.
func (k Keeper) apply(ctx sdk.Context, sender sdk.AccAddress, raw json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var msg hostMsg
	if err := dec.Decode(&msg); err != nil {
		return sdkioerrors.Wrap(wasmtypes.ErrUnknownMsg, err.Error())
	}
	gov := k.native.GetAuthority()
	switch {
	case msg.CheckProposal != nil:
		msgs, err := k.proposalMsgs(ctx, msg.CheckProposal.ProposalID)
		if err != nil {
			return err
		}
		return k.native.CheckProposalMsgs(ctx, msgs)
	case msg.ExecuteProposal != nil:
		if !sender.Equals(adapterAddr) {
			return sdkerrors.ErrUnauthorized.Wrap("only the end blocker executes proposals")
		}
		return k.executeProposal(ctx, msg.ExecuteProposal.ProposalID)
	case msg.SendFromCaller != nil:
		// A contract reached by a passed proposal can call x-gov with another
		// sender while this handler is still in effect.
		if msg.SendFromCaller.From != sender.String() || msg.SendFromCaller.To != gov {
			return sdkerrors.ErrUnauthorized.Wrap("x-gov may only move its caller's deposit")
		}
		return k.bank.SendCoinsFromAccountToModule(ctx, sender, govtypes.ModuleName, msg.SendFromCaller.Amount)
	case msg.SendFromModule != nil:
		to, err := sdk.AccAddressFromBech32(msg.SendFromModule.To)
		if err != nil {
			return err
		}
		return k.bank.SendCoinsFromModuleToAccount(ctx, govtypes.ModuleName, to, msg.SendFromModule.Amount)
	case msg.BurnFromModule != nil:
		return k.bank.BurnCoins(ctx, govtypes.ModuleName, msg.BurnFromModule.Amount)
	case msg.EmitEvent != nil:
		event := sdk.NewEvent(msg.EmitEvent.Kind)
		for _, attribute := range msg.EmitEvent.Attributes {
			event = event.AppendAttributes(sdk.NewAttribute(attribute[0], attribute[1]))
		}
		ctx.EventManager().EmitEvent(event)
		return nil
	default:
		return wasmtypes.ErrUnknownMsg
	}
}

// proposalAnys joins the stored message chunks of a proposal.
func proposalAnys(store storetypes.KVStore, id uint64) (*v1.MsgSubmitProposal, error) {
	var bz []byte
	for index := uint32(0); ; index++ {
		chunk := store.Get(binary.BigEndian.AppendUint32(messageChunkPrefix(id), index))
		if chunk == nil {
			break
		}
		bz = append(bz, chunk...)
	}
	// The contract stores `repeated Any messages = 1`, a prefix of this type.
	var stored v1.MsgSubmitProposal
	return &stored, stored.Unmarshal(bz)
}

func (k Keeper) proposalMsgs(ctx sdk.Context, id uint64) ([]sdk.Msg, error) {
	addr, _ := k.contractAddr(ctx)
	stored, err := proposalAnys(k.state(ctx, addr), id)
	if err != nil {
		return nil, err
	}
	if err := stored.UnpackInterfaces(k.cdc); err != nil {
		return nil, err
	}
	return stored.GetMsgs()
}

// executeProposal runs a passed proposal's messages as the gov account. The
// Wasm dispatcher discards their state changes when it returns an error.
func (k Keeper) executeProposal(ctx sdk.Context, id uint64) (err error) {
	msgs, err := k.proposalMsgs(ctx, id)
	if err != nil {
		return err
	}
	defer func() {
		if r := recover(); r != nil {
			// The dispatcher turns running out of the proposal's gas into an error.
			if _, ok := r.(sdk.ErrorOutOfGas); ok {
				panic(r)
			}
			err = fmt.Errorf("proposal %d message panicked: %v", id, r)
		}
	}()
	// Events reach the block only if every message succeeds, because nothing
	// rolls back the callback's event manager.
	var events sdk.Events
	for _, msg := range msgs {
		handler := k.native.Router().Handler(msg)
		if handler == nil {
			return govtypes.ErrUnroutableProposalMsg.Wrap(sdk.MsgTypeURL(msg))
		}
		result, err := handler(ctx, msg)
		if err != nil {
			k.native.Logger(ctx).Info("proposal message failed",
				"proposal", id, "message", sdk.MsgTypeURL(msg), "error", err.Error())
			return err
		}
		events = append(events, result.GetEvents()...)
	}
	ctx.EventManager().EmitEvents(events)
	return nil
}

// EndBlock closes expired proposals.
func (k Keeper) EndBlock(ctx sdk.Context) {
	addr, active := k.contractAddr(ctx)
	if !active {
		sdkgov.EndBlocker(ctx, k.native)
		return
	}
	for k.proposalDue(ctx, addr) {
		if err := k.closeProposal(ctx, addr); err != nil {
			k.native.Logger(ctx).Error("x-gov end block failed", "error", err.Error())
			// The proposal rolled back. Record its result in a fresh callback.
			if err := k.execute(ctx, adapterAddr, endBlockGasLimit, "fail_closing", struct{}{}); err != nil {
				k.native.Logger(ctx).Error("x-gov could not record failed proposal", "error", err.Error())
				return
			}
		}
	}
}

// Commit pages together so an error on a later page leaves the deposit
// records and module balance consistent with the proposal's total deposit.
func (k Keeper) closeProposal(ctx sdk.Context, addr sdk.AccAddress) error {
	cache, commit := ctx.CacheContext()
	for {
		if err := k.execute(cache, adapterAddr, endBlockGasLimit, "end_block", struct{}{}); err != nil {
			return err
		}
		if !k.state(cache, addr).Has(closingKey) {
			commit()
			return nil
		}
	}
}

// proposalDue reads the contract's queues, so that most blocks need no VM call.
func (k Keeper) proposalDue(ctx sdk.Context, addr sdk.AccAddress) bool {
	store := k.state(ctx, addr)
	if store.Has(closingKey) {
		return true
	}
	now := uint64(ctx.BlockTime().UnixNano())
	for _, queue := range [][]byte{inactiveQueuePrefix, activeQueuePrefix} {
		iter := storetypes.KVStorePrefixIterator(store, queue)
		due := iter.Valid() && binary.BigEndian.Uint64(iter.Key()[len(queue):]) <= now
		iter.Close()
		if due {
			return true
		}
	}
	return false
}
