package keeper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// XGrant lists the native operations a system contract role may perform in
// ordinary transactions. The zero value grants nothing.
type XGrant = types.XGrant

// SetXGrant replaces a registered role's grant, during genesis or a software
// upgrade.
func (k Keeper) SetXGrant(ctx sdk.Context, role string, grant XGrant) error {
	if _, ok := k.XContract(ctx, role); !ok {
		return types.ErrNotFound.Wrapf("X contract role %q", role)
	}
	if err := grant.Validate(); err != nil {
		return err
	}
	bz, err := grant.Marshal()
	if err != nil {
		return err
	}
	ctx.KVStore(k.storeKey).Set(append(types.XGrantPrefix, role...), bz)
	return nil
}

// xGrantExport returns the stored grant for genesis, or nil when there is
// none, so exports of chains without grants do not change.
func (k Keeper) xGrantExport(ctx sdk.Context, role string) *XGrant {
	if role == "" || !ctx.KVStore(k.storeKey).Has(append(types.XGrantPrefix, role...)) {
		return nil
	}
	grant := k.XGrantOf(ctx, role)
	return &grant
}

// XGrantOf returns the role's grant, or the zero grant.
func (k Keeper) XGrantOf(ctx sdk.Context, role string) XGrant {
	var grant XGrant
	if bz := ctx.KVStore(k.storeKey).Get(append(types.XGrantPrefix, role...)); bz != nil {
		if err := grant.Unmarshal(bz); err != nil {
			panic(fmt.Errorf("decode X grant for %q: %w", role, err))
		}
	}
	return grant
}

// xRoleNoGas looks the role up without charging gas, so that contracts
// without a role pay what they paid before grants and role routing existed.
func (k Keeper) xRoleNoGas(ctx sdk.Context, addr sdk.AccAddress) string {
	return k.xRole(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), addr)
}

func denomAllowed(patterns []string, denom string) bool {
	for _, p := range patterns {
		if prefix, ok := strings.CutSuffix(p, "*"); ok && strings.HasPrefix(denom, prefix) || p == denom {
			return true
		}
	}
	return false
}

// XMsg is the JSON a system contract sends as CosmosMsg::Custom. Exactly one
// field is set.
type XMsg struct {
	Mint           *XMint           `json:"mint,omitempty"`
	Burn           *XBurn           `json:"burn,omitempty"`
	SendFromModule *XSendFromModule `json:"send_from_module,omitempty"`
	SendFromCaller *XSendFromCaller `json:"send_from_caller,omitempty"`
	AsModule       *XAsModule       `json:"as_module,omitempty"`
	// SetDenomMetadata replaces bank metadata for a denom in Grant.Metadata.
	SetDenomMetadata *XSetDenomMetadata `json:"set_denom_metadata,omitempty"`
}

type XSetDenomMetadata struct {
	Metadata banktypes.Metadata `json:"metadata"`
}

// XAsModule dispatches one standard message with the module account as
// sender. Custom messages cannot be wrapped.
type XAsModule struct {
	Msg wvm.CosmosMsg `json:"msg"`
}

type XMint struct {
	Denom  string      `json:"denom"`
	Amount sdkmath.Int `json:"amount"`
	To     string      `json:"to"`
}

// XBurn burns from the contract itself when From is empty.
type XBurn struct {
	Denom  string      `json:"denom"`
	Amount sdkmath.Int `json:"amount"`
	From   string      `json:"from,omitempty"`
}

type XSendFromModule struct {
	To     string    `json:"to"`
	Amount sdk.Coins `json:"amount"`
}

// XSendFromCaller moves funds of the account that called the contract
// directly in a signed transaction message.
type XSendFromCaller struct {
	From   string    `json:"from"`
	To     string    `json:"to"`
	Amount sdk.Coins `json:"amount"`
}

// XBankKeeper is the bank surface the grants use.
type XBankKeeper interface {
	MintCoins(ctx sdk.Context, module string, amt sdk.Coins) error
	BurnCoins(ctx sdk.Context, module string, amt sdk.Coins) error
	SendCoins(ctx sdk.Context, from, to sdk.AccAddress, amt sdk.Coins) error
	SendCoinsFromModuleToAccount(ctx sdk.Context, module string, to sdk.AccAddress, amt sdk.Coins) error
	SendCoinsFromAccountToModule(ctx sdk.Context, from sdk.AccAddress, module string, amt sdk.Coins) error
	BlockedAddr(addr sdk.AccAddress) bool
	SetDenomMetaData(ctx sdk.Context, md banktypes.Metadata)
}

// XAccountKeeper resolves accounts for the grants.
type XAccountKeeper interface {
	GetAccount(ctx sdk.Context, addr sdk.AccAddress) authtypes.AccountI
	GetModuleAddressAndPermissions(name string) (sdk.AccAddress, []string)
}

// xSignerCheckGasPerByte prices decoding the transaction for send_from_caller.
const xSignerCheckGasPerByte = 10

// xNestedKey marks a context that a contract's message created: contracts
// reached through it were not called directly by a signer.
type xNestedKey struct{}

// xSignerKey carries a signer a Go adapter verified, for one contract call.
type xSignerKey struct{}

type xSigner struct{ contract, caller sdk.AccAddress }

// ExecuteXWithSigner runs a role's contract for a Go adapter that has already
// checked caller's protobuf signature, with caller as the sender. For this
// call, and its replies, the contract may use send_from_caller from caller.
// Contracts it calls do not inherit that. A failed call writes nothing.
func (k *Keeper) ExecuteXWithSigner(ctx sdk.Context, role string, caller sdk.AccAddress, msg []byte, funds sdk.Coins) ([]byte, error) {
	addr, ok := k.XContract(ctx, role)
	if !ok {
		return nil, types.ErrNotFound.Wrapf("no registered instance for %s", role)
	}
	cache, commit := ctx.WithValue(xNestedKey{}, false).WithValue(xSignerKey{}, xSigner{addr, caller}).CacheContext()
	data, err := NewDefaultPermissionKeeper(k).Execute(cache, addr, caller, msg, funds)
	if err != nil {
		return nil, err
	}
	commit()
	return data, nil
}

// XRoleHandler applies a role's own custom messages, such as x/staking's
// ordered effects, and returns the message's data.
type XRoleHandler func(ctx sdk.Context, raw json.RawMessage) ([]byte, error)

// XHost routes custom messages: a lifecycle callback's own handler first,
// then the emitting contract's role grant, then its role's handler for any
// message that is not a grant operation. Everything else is denied.
type XHost struct {
	next     Messenger
	keeper   *Keeper
	bank     XBankKeeper
	accounts XAccountKeeper
	decodeTx sdk.TxDecoder
	handlers map[string]XRoleHandler
}

// NewXHost wraps next, which handles every non-custom message. A nil keeper
// leaves only lifecycle callbacks.
func NewXHost(next Messenger, k *Keeper, bank XBankKeeper, accounts XAccountKeeper, decodeTx sdk.TxDecoder, handlers map[string]XRoleHandler) *XHost {
	return &XHost{next, k, bank, accounts, decodeTx, handlers}
}

// xOperations are the grant operations; XMsg has one field for each.
var xOperations = map[string]bool{
	"mint": true, "burn": true, "send_from_module": true, "send_from_caller": true,
	"as_module": true, "set_denom_metadata": true,
}

// DispatchMsg marks every message a contract sends so that contracts it
// reaches know they were not called directly by a transaction. Contracts
// without a role get the same error and gas as before grants existed.
func (h *XHost) DispatchMsg(ctx sdk.Context, actor sdk.AccAddress, port string, msg wvm.CosmosMsg) ([]sdk.Event, [][]byte, error) {
	if msg.Custom == nil {
		return h.next.DispatchMsg(ctx.WithValue(xNestedKey{}, true), actor, port, msg)
	}
	if call, ok := ctx.Value(callbackKey{}).(callback); ok && call.actor.Equals(actor) {
		return nil, nil, DispatchXMessage(ctx, actor, msg.Custom)
	}
	role := ""
	if h.keeper != nil {
		role = h.keeper.xRoleNoGas(ctx, actor)
	}
	if role == "" {
		return nil, nil, DispatchXMessage(ctx, actor, msg.Custom)
	}
	if handler, ok := h.handlers[role]; ok && !isXOperation(msg.Custom) {
		events := sdk.NewEventManager()
		data, err := handler(ctx.WithEventManager(events).WithValue(xNestedKey{}, true), msg.Custom)
		if err != nil {
			return nil, nil, err
		}
		if data == nil {
			return events.Events(), nil, nil
		}
		return events.Events(), [][]byte{data}, nil
	}
	// Gas-free like the role lookup, so a role contract's message that no
	// grant covers costs what it did before grants existed.
	grant := h.keeper.XGrantOf(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), role)
	dec := json.NewDecoder(bytes.NewReader(msg.Custom))
	dec.DisallowUnknownFields()
	var op XMsg
	if err := dec.Decode(&op); err != nil {
		return nil, nil, sdkioerrors.Wrap(types.ErrUnknownMsg, err.Error())
	}
	if op.count() != 1 {
		return nil, nil, types.ErrUnknownMsg.Wrap("X contract message needs exactly one operation")
	}
	if op.AsModule != nil {
		if !grant.ActAsModule {
			return nil, nil, unauthorized("%s may not act as its module account", role)
		}
		if op.AsModule.Msg.Custom != nil {
			return nil, nil, unauthorized("as_module cannot wrap a custom message")
		}
		module := authtypes.NewModuleAddress(grant.Module)
		return h.next.DispatchMsg(ctx.WithValue(xNestedKey{}, true), module, "", op.AsModule.Msg)
	}
	events := sdk.NewEventManager()
	if err := h.apply(ctx.WithEventManager(events), actor, role, grant, op); err != nil {
		return nil, nil, err
	}
	return events.Events(), nil, nil
}

func isXOperation(raw json.RawMessage) bool {
	var probe map[string]json.RawMessage
	if json.Unmarshal(raw, &probe) != nil || len(probe) != 1 {
		return false
	}
	for name := range probe {
		return xOperations[name]
	}
	return false
}

func unauthorized(format string, args ...any) error {
	return sdkioerrors.Wrapf(sdkerrors.ErrUnauthorized, "X contract: "+format, args...)
}

func (m XMsg) count() (n int) {
	for _, set := range []bool{m.Mint != nil, m.Burn != nil, m.SendFromModule != nil,
		m.SendFromCaller != nil, m.AsModule != nil, m.SetDenomMetadata != nil} {
		if set {
			n++
		}
	}
	return n
}

func (h *XHost) apply(ctx sdk.Context, actor sdk.AccAddress, role string, grant XGrant, op XMsg) error {
	switch {
	case op.Mint != nil:
		return h.mint(ctx, role, grant, *op.Mint)
	case op.Burn != nil:
		return h.burn(ctx, actor, role, grant, *op.Burn)
	case op.SetDenomMetadata != nil:
		md := op.SetDenomMetadata.Metadata
		if !denomAllowed(grant.Metadata, md.Base) {
			return unauthorized("%s may not set metadata for %q", role, md.Base)
		}
		if err := md.Validate(); err != nil {
			return sdkioerrors.Wrap(types.ErrInvalid, err.Error())
		}
		h.bank.SetDenomMetaData(ctx, md)
		return nil
	case op.SendFromModule != nil:
		if !grant.SendFromModule {
			return unauthorized("%s may not spend its module account", role)
		}
		to, coins, err := parseSend(op.SendFromModule.To, op.SendFromModule.Amount)
		if err != nil {
			return err
		}
		// The bank keeper panics on an unknown module account.
		if addr, _ := h.accounts.GetModuleAddressAndPermissions(grant.Module); addr == nil {
			return unauthorized("unknown module account %q", grant.Module)
		}
		return h.bank.SendCoinsFromModuleToAccount(ctx, grant.Module, to, coins)
	default:
		if !grant.SendFromCaller {
			return unauthorized("%s may not spend from its caller", role)
		}
		from, err := sdk.AccAddressFromBech32(op.SendFromCaller.From)
		if err != nil {
			return err
		}
		to, coins, err := parseSend(op.SendFromCaller.To, op.SendFromCaller.Amount)
		if err != nil {
			return err
		}
		if err := h.calledBySigner(ctx, actor, from); err != nil {
			return err
		}
		return h.bank.SendCoins(ctx, from, to, coins)
	}
}

func parseSend(toStr string, coins sdk.Coins) (sdk.AccAddress, sdk.Coins, error) {
	to, err := sdk.AccAddressFromBech32(toStr)
	if err != nil {
		return nil, nil, err
	}
	coins = coins.Sort()
	if coins.Empty() {
		return nil, nil, sdkerrors.ErrInvalidCoins.Wrap("empty amount")
	}
	if err := coins.Validate(); err != nil {
		return nil, nil, sdkioerrors.Wrap(sdkerrors.ErrInvalidCoins, err.Error())
	}
	return to, coins, nil
}

func parseCoin(denom string, amount sdkmath.Int) (sdk.Coins, error) {
	coin := sdk.Coin{Denom: denom, Amount: amount}
	if amount.IsNil() || !amount.IsPositive() {
		return nil, sdkerrors.ErrInvalidCoins.Wrap("amount must be positive")
	}
	if err := coin.Validate(); err != nil {
		return nil, sdkioerrors.Wrap(sdkerrors.ErrInvalidCoins, err.Error())
	}
	return sdk.Coins{coin}, nil
}

// isModuleOrBlocked refuses module accounts as token factory does, including
// ones the bank keeper does not block, such as gov.
func (h *XHost) isModuleOrBlocked(ctx sdk.Context, addr sdk.AccAddress) bool {
	_, isModule := h.accounts.GetAccount(ctx, addr).(authtypes.ModuleAccountI)
	return isModule || h.bank.BlockedAddr(addr)
}

// moduleWith checks the permission up front because the bank keeper panics
// on an unknown module account or one without it.
func (h *XHost) moduleWith(name, permission string) error {
	addr, perms := h.accounts.GetModuleAddressAndPermissions(name)
	if addr != nil && slices.Contains(perms, permission) {
		return nil
	}
	return unauthorized("module account %q lacks %s permission", name, permission)
}

func (h *XHost) mint(ctx sdk.Context, role string, grant XGrant, op XMint) error {
	if !denomAllowed(grant.Mint, op.Denom) {
		return unauthorized("%s may not mint %q", role, op.Denom)
	}
	coins, err := parseCoin(op.Denom, op.Amount)
	if err != nil {
		return err
	}
	to, err := sdk.AccAddressFromBech32(op.To)
	if err != nil {
		return err
	}
	if h.isModuleOrBlocked(ctx, to) {
		return unauthorized("may not mint to %s", to)
	}
	if err := h.moduleWith(grant.Module, authtypes.Minter); err != nil {
		return err
	}
	if err := h.bank.MintCoins(ctx, grant.Module, coins); err != nil {
		return err
	}
	return h.bank.SendCoinsFromModuleToAccount(ctx, grant.Module, to, coins)
}

// burn takes a Burn denom from the contract itself, a BurnFromAny denom from
// any user account, as token factory admins may, and any denom from a caller
// who signed this call, when the role may spend from its caller.
func (h *XHost) burn(ctx sdk.Context, actor sdk.AccAddress, role string, grant XGrant, op XBurn) error {
	coins, err := parseCoin(op.Denom, op.Amount)
	if err != nil {
		return err
	}
	from := actor
	if op.From != "" {
		if from, err = sdk.AccAddressFromBech32(op.From); err != nil {
			return err
		}
	}
	switch {
	case from.Equals(actor) && denomAllowed(grant.Burn, op.Denom):
	case !from.Equals(actor) && denomAllowed(grant.BurnFromAny, op.Denom):
	case !from.Equals(actor) && grant.SendFromCaller:
		if err := h.calledBySigner(ctx, actor, from); err != nil {
			return err
		}
	default:
		return unauthorized("%s may not burn %q from %s", role, op.Denom, from)
	}
	if h.isModuleOrBlocked(ctx, from) {
		return unauthorized("may not burn from %s", from)
	}
	if err := h.moduleWith(grant.Module, authtypes.Burner); err != nil {
		return err
	}
	if err := h.bank.SendCoinsFromAccountToModule(ctx, from, grant.Module, coins); err != nil {
		return err
	}
	return h.bank.BurnCoins(ctx, grant.Module, coins)
}

// calledBySigner requires that the contract is the outermost Wasm frame and
// that the transaction holds a message from `from`, who signed it, executing
// this contract. Contract-to-contract calls and EVM precompile calls fail.
func (h *XHost) calledBySigner(ctx sdk.Context, actor, from sdk.AccAddress) error {
	if nested, _ := ctx.Value(xNestedKey{}).(bool); nested {
		return unauthorized("send_from_caller needs a direct call from the signer")
	}
	if signer, ok := ctx.Value(xSignerKey{}).(xSigner); ok && signer.contract.Equals(actor) {
		if signer.caller.Equals(from) {
			return nil
		}
		return unauthorized("%s is not the signer of this call", from)
	}
	txBytes := ctx.TxBytes()
	if len(txBytes) == 0 || h.decodeTx == nil {
		return unauthorized("send_from_caller needs a signed transaction")
	}
	ctx.GasMeter().ConsumeGas(uint64(len(txBytes))*xSignerCheckGasPerByte, "X contract signer check")
	tx, err := h.decodeTx(txBytes)
	if err != nil {
		return err
	}
	for _, m := range tx.GetMsgs() {
		exec, ok := m.(*types.MsgExecuteContract)
		if !ok {
			continue
		}
		sender, err1 := sdk.AccAddressFromBech32(exec.Sender)
		contract, err2 := sdk.AccAddressFromBech32(exec.Contract)
		if err1 == nil && err2 == nil && sender.Equals(from) && contract.Equals(actor) {
			return nil
		}
	}
	return unauthorized("%s did not sign a call to %s", from, actor)
}
