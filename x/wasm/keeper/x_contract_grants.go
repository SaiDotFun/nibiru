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
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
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
	// Metadata lists denom patterns whose bank metadata the contract sets.
	Metadata []string `json:"metadata,omitempty"`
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
	for _, pattern := range append(append(append([]string{}, grant.Mint...), grant.Burn...), grant.Metadata...) {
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
	grant := h.keeper.XGrantOf(ctx, role)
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

// burn takes a granted denom from the contract or any user account, as token
// admins may. Any other denom may be burned only from a caller who signed a
// direct call, when the role may spend from its caller.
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
	if !denomAllowed(grant.Burn, op.Denom) {
		if !grant.SendFromCaller || op.From == "" {
			return unauthorized("%s may not burn %q", role, op.Denom)
		}
		if err := h.calledBySigner(ctx, actor, from); err != nil {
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
