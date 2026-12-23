package keeper

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// xGrantPrefix keys each role's XGrant. It follows XRolePrefix (0x12).
var xGrantPrefix = []byte{0x13}

// XGrant lists the native operations a system contract role may perform in
// ordinary transactions. The zero value grants nothing.
type XGrant struct {
	// Module is the role's own module account: the source of
	// send_from_module and the account that mints and burns.
	Module string `json:"module,omitempty"`
	// Mint and Burn list denoms: an exact denom, or a prefix ending in "*".
	Mint           []string `json:"mint,omitempty"`
	Burn           []string `json:"burn,omitempty"`
	SendFromModule bool     `json:"send_from_module,omitempty"`
	SendFromCaller bool     `json:"send_from_caller,omitempty"`
	// ActAsModule lets the contract send any standard CosmosMsg with its
	// module account as sender, so authority checks keep today's address.
	ActAsModule bool `json:"act_as_module,omitempty"`
}

// SetXGrant replaces a registered role's grant, during genesis or a software
// upgrade.
func (k Keeper) SetXGrant(ctx sdk.Context, role string, grant XGrant) error {
	if _, ok := k.XContract(ctx, role); !ok {
		return types.ErrNotFound.Wrapf("X contract role %q", role)
	}
	if grant.Module == "" && (len(grant.Mint) > 0 || len(grant.Burn) > 0 || grant.SendFromModule || grant.ActAsModule) {
		return types.ErrInvalid.Wrap("X grant needs a module account")
	}
	for _, pattern := range append(append([]string{}, grant.Mint...), grant.Burn...) {
		if err := sdk.ValidateDenom(strings.TrimSuffix(pattern, "*")); err != nil {
			return types.ErrInvalid.Wrapf("X grant denom %q: %s", pattern, err)
		}
	}
	bz, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	ctx.KVStore(k.storeKey).Set(append(xGrantPrefix, role...), bz)
	return nil
}

// XGrantOf returns the role's grant, or the zero grant.
func (k Keeper) XGrantOf(ctx sdk.Context, role string) XGrant {
	var grant XGrant
	if bz := ctx.KVStore(k.storeKey).Get(append(xGrantPrefix, role...)); bz != nil {
		if err := json.Unmarshal(bz, &grant); err != nil {
			panic(fmt.Errorf("decode X grant for %q: %w", role, err))
		}
	}
	return grant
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
}

// XAccountKeeper resolves accounts for the grants.
type XAccountKeeper interface {
	GetAccount(ctx sdk.Context, addr sdk.AccAddress) authtypes.AccountI
	GetModuleAccount(ctx sdk.Context, name string) authtypes.ModuleAccountI
}

// xSignerCheckGasPerByte prices decoding the transaction for send_from_caller.
const xSignerCheckGasPerByte = 10

type xNestedKey struct{}

// XHost routes custom messages: a lifecycle callback's own handler first,
// then the emitting contract's role grant. Everything else is denied.
type XHost struct {
	next     Messenger
	keeper   *Keeper
	bank     XBankKeeper
	accounts XAccountKeeper
	decodeTx sdk.TxDecoder
}

// NewXHost wraps next, which handles every non-custom message. A nil keeper
// leaves only lifecycle callbacks.
func NewXHost(next Messenger, k *Keeper, bank XBankKeeper, accounts XAccountKeeper, decodeTx sdk.TxDecoder) *XHost {
	return &XHost{next, k, bank, accounts, decodeTx}
}

// DispatchMsg marks every message a contract sends so that contracts it
// reaches know they were not called directly by a transaction.
func (h *XHost) DispatchMsg(ctx sdk.Context, actor sdk.AccAddress, port string, msg wvm.CosmosMsg) ([]sdk.Event, [][]byte, error) {
	if msg.Custom == nil {
		return h.next.DispatchMsg(ctx.WithValue(xNestedKey{}, true), actor, port, msg)
	}
	if call, ok := ctx.Value(callbackKey{}).(callback); ok && call.actor.Equals(actor) {
		return nil, nil, DispatchXMessage(ctx, actor, msg.Custom)
	}
	if module, inner, ok, err := h.asModule(ctx, actor, msg.Custom); ok || err != nil {
		if err != nil {
			return nil, nil, err
		}
		return h.next.DispatchMsg(ctx.WithValue(xNestedKey{}, true), module, "", inner)
	}
	events := sdk.NewEventManager()
	if err := h.apply(ctx.WithEventManager(events), actor, msg.Custom); err != nil {
		return nil, nil, err
	}
	return events.Events(), nil, nil
}

func unauthorized(format string, args ...any) error {
	return sdkioerrors.Wrapf(sdkerrors.ErrUnauthorized, "X contract: "+format, args...)
}

// asModule reports whether raw is an as_module message and, if the role may
// act as its module account, returns that account and the inner message.
func (h *XHost) asModule(ctx sdk.Context, actor sdk.AccAddress, raw json.RawMessage) (sdk.AccAddress, wvm.CosmosMsg, bool, error) {
	var probe map[string]json.RawMessage
	if json.Unmarshal(raw, &probe) != nil || len(probe) != 1 || probe["as_module"] == nil {
		return nil, wvm.CosmosMsg{}, false, nil
	}
	if h.keeper == nil {
		return nil, wvm.CosmosMsg{}, true, unauthorized("no grants")
	}
	role := h.keeper.xRole(ctx, actor)
	if role == "" {
		return nil, wvm.CosmosMsg{}, true, unauthorized("%s is not a system contract", actor)
	}
	grant := h.keeper.XGrantOf(ctx, role)
	if !grant.ActAsModule {
		return nil, wvm.CosmosMsg{}, true, unauthorized("%s may not act as its module account", role)
	}
	var op XAsModule
	if err := json.Unmarshal(probe["as_module"], &op); err != nil {
		return nil, wvm.CosmosMsg{}, true, sdkioerrors.Wrap(types.ErrUnknownMsg, err.Error())
	}
	if op.Msg.Custom != nil {
		return nil, wvm.CosmosMsg{}, true, unauthorized("as_module cannot wrap a custom message")
	}
	return authtypes.NewModuleAddress(grant.Module), op.Msg, true, nil
}

func (h *XHost) apply(ctx sdk.Context, actor sdk.AccAddress, raw json.RawMessage) error {
	if h.keeper == nil {
		return unauthorized("no grants")
	}
	role := h.keeper.xRole(ctx, actor)
	if role == "" {
		return unauthorized("%s is not a system contract", actor)
	}
	grant := h.keeper.XGrantOf(ctx, role)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var msg XMsg
	if err := dec.Decode(&msg); err != nil {
		return sdkioerrors.Wrap(types.ErrUnknownMsg, err.Error())
	}
	switch {
	case msg.Mint != nil && msg.Burn == nil && msg.SendFromModule == nil && msg.SendFromCaller == nil:
		return h.mint(ctx, role, grant, *msg.Mint)
	case msg.Burn != nil && msg.Mint == nil && msg.SendFromModule == nil && msg.SendFromCaller == nil:
		return h.burn(ctx, actor, role, grant, *msg.Burn)
	case msg.SendFromModule != nil && msg.Mint == nil && msg.Burn == nil && msg.SendFromCaller == nil:
		if !grant.SendFromModule {
			return unauthorized("%s may not spend its module account", role)
		}
		to, coins, err := parseSend(msg.SendFromModule.To, msg.SendFromModule.Amount)
		if err != nil {
			return err
		}
		return h.bank.SendCoinsFromModuleToAccount(ctx, grant.Module, to, coins)
	case msg.SendFromCaller != nil && msg.Mint == nil && msg.Burn == nil && msg.SendFromModule == nil:
		if !grant.SendFromCaller {
			return unauthorized("%s may not spend from its caller", role)
		}
		from, err := sdk.AccAddressFromBech32(msg.SendFromCaller.From)
		if err != nil {
			return err
		}
		to, coins, err := parseSend(msg.SendFromCaller.To, msg.SendFromCaller.Amount)
		if err != nil {
			return err
		}
		if err := h.calledBySigner(ctx, actor, from); err != nil {
			return err
		}
		return h.bank.SendCoins(ctx, from, to, coins)
	}
	return types.ErrUnknownMsg.Wrap("X contract message needs exactly one operation")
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

// moduleWith checks the permission up front because the bank keeper panics
// on a module account without it.
func (h *XHost) moduleWith(ctx sdk.Context, name, permission string) error {
	acc := h.accounts.GetModuleAccount(ctx, name)
	if acc == nil || !acc.HasPermission(permission) {
		return unauthorized("module account %q lacks %s permission", name, permission)
	}
	return nil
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
	if err := h.moduleWith(ctx, grant.Module, authtypes.Minter); err != nil {
		return err
	}
	if err := h.bank.MintCoins(ctx, grant.Module, coins); err != nil {
		return err
	}
	return h.bank.SendCoinsFromModuleToAccount(ctx, grant.Module, to, coins)
}

func (h *XHost) burn(ctx sdk.Context, actor sdk.AccAddress, role string, grant XGrant, op XBurn) error {
	if !denomAllowed(grant.Burn, op.Denom) {
		return unauthorized("%s may not burn %q", role, op.Denom)
	}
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
	if _, isModule := h.accounts.GetAccount(ctx, from).(authtypes.ModuleAccountI); isModule || h.bank.BlockedAddr(from) {
		return unauthorized("may not burn from %s", from)
	}
	if err := h.moduleWith(ctx, grant.Module, authtypes.Burner); err != nil {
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
	if ctx.Value(xNestedKey{}) != nil {
		return unauthorized("send_from_caller needs a direct call from the signer")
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
