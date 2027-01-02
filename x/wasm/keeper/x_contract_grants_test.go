package keeper

import (
	"encoding/json"
	"testing"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmtesting"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	xTestRole   = "x/test"
	xTestModule = "grant_test" // Minter and Burner in the test app
)

// xFixture runs contracts whose execute message is the JSON list of
// submessages they return, so each test states exactly what a contract sends.
type xFixture struct {
	ctx     sdk.Context
	keepers TestKeepers
	host    *XHost
	system  sdk.AccAddress // registered as xTestRole
	plain   sdk.AccAddress // an ordinary contract
	user    sdk.AccAddress
	replies map[uint64][]wvm.SubMsg
	got     []wvm.Reply
	senders []string
	engine  *wasmtesting.MockWasmEngine
	codes   map[string]wasmvm.WasmCode
}

func newXFixture(t *testing.T) *xFixture { t.Helper(); return newXFixtureOn(t, false) }

// newXFixtureOn with base set wires ud/rome-base's handler instead of XHost.
func newXFixtureOn(t *testing.T, base bool) *xFixture {
	t.Helper()
	f := &xFixture{replies: map[uint64][]wvm.SubMsg{}}
	engine := &wasmtesting.MockWasmEngine{}
	wasmtesting.MakeInstantiable(engine)
	codes := map[string]wasmvm.WasmCode{}
	engine.StoreCodeFn = func(code wasmvm.WasmCode) (wasmvm.Checksum, error) {
		hash, err := wasmtesting.HashOnlyStoreCodeFn(code)
		codes[string(hash)] = code
		return hash, err
	}
	engine.StoreCodeUncheckedFn = engine.StoreCodeFn
	engine.GetCodeFn = func(hash wasmvm.Checksum) (wasmvm.WasmCode, error) { return codes[string(hash)], nil }
	f.engine, f.codes = engine, codes
	engine.ExecuteFn = func(_ wasmvm.Checksum, _ wvm.Env, info wvm.MessageInfo, msg []byte, _ wasmvm.KVStore, _ wasmvm.GoAPI, _ wasmvm.Querier, _ wasmvm.GasMeter, _ uint64, _ wvm.UFraction) (*wvm.Response, uint64, error) {
		f.senders = append(f.senders, info.Sender)
		var msgs []wvm.SubMsg
		if err := json.Unmarshal(msg, &msgs); err != nil {
			return nil, 0, err
		}
		return &wvm.Response{Messages: msgs}, 0, nil
	}
	engine.ReplyFn = func(_ wasmvm.Checksum, _ wvm.Env, reply wvm.Reply, _ wasmvm.KVStore, _ wasmvm.GoAPI, _ wasmvm.Querier, _ wasmvm.GasMeter, _ uint64, _ wvm.UFraction) (*wvm.Response, uint64, error) {
		f.got = append(f.got, reply)
		return &wvm.Response{Messages: f.replies[reply.ID]}, 0, nil
	}
	f.ctx, f.keepers = CreateTestInput(t, false, AvailableCapabilities,
		WithWasmEngine(engine),
		WithMessageHandlerDecorator(func(old Messenger) Messenger {
			if base {
				return baseMessenger{old}
			}
			f.host = NewXHost(baseMessenger{old}, nil, nil, nil, nil)
			return f.host
		}),
	)
	k := f.keepers
	if !base {
		f.host.keeper, f.host.bank, f.host.accounts = k.WasmKeeper, k.BankKeeper, k.AccountKeeper
	}

	code := StoreRandomContract(t, f.ctx, k, engine)
	instantiate := func(label string) sdk.AccAddress {
		addr, _, err := k.ContractKeeper.Instantiate(f.ctx, code.CodeID, code.CreatorAddr, nil, []byte(`{}`), label, nil)
		require.NoError(t, err)
		return addr
	}
	f.system, f.plain = instantiate("system"), instantiate("plain")
	require.NoError(t, k.WasmKeeper.RegisterXContract(f.ctx, xTestRole, f.system))
	f.user = k.Faucet.NewFundedRandomAccount(f.ctx, sdk.NewInt64Coin("unibi", 1000))
	return f
}

func (f *xFixture) grant(t *testing.T, g XGrant) {
	t.Helper()
	require.NoError(t, f.keepers.WasmKeeper.SetXGrant(f.ctx, xTestRole, g))
}

func custom(t *testing.T, v any) wvm.SubMsg {
	t.Helper()
	bz, err := json.Marshal(v)
	require.NoError(t, err)
	return wvm.SubMsg{Msg: wvm.CosmosMsg{Custom: bz}, ReplyOn: wvm.ReplyNever}
}

func execMsg(t *testing.T, contract sdk.AccAddress, msgs ...wvm.SubMsg) wvm.SubMsg {
	t.Helper()
	bz, err := json.Marshal(msgs)
	require.NoError(t, err)
	return wvm.SubMsg{
		Msg:     wvm.CosmosMsg{Wasm: &wvm.WasmMsg{Execute: &wvm.ExecuteMsg{ContractAddr: contract.String(), Msg: bz}}},
		ReplyOn: wvm.ReplyNever,
	}
}

// exec delivers a MsgExecuteContract from sender to contract, in a cache
// that is kept only on success, like a delivered transaction message.
func (f *xFixture) exec(t *testing.T, ctx sdk.Context, sender, contract sdk.AccAddress, msgs ...wvm.SubMsg) error {
	t.Helper()
	bz, err := json.Marshal(msgs)
	require.NoError(t, err)
	cache, commit := ctx.CacheContext()
	_, err = NewMsgServerImpl(f.keepers.WasmKeeper).ExecuteContract(sdk.WrapSDKContext(cache), &types.MsgExecuteContract{
		Sender: sender.String(), Contract: contract.String(), Msg: bz,
	})
	if err == nil {
		commit()
	}
	return err
}

// execUnsigned calls the keeper directly, as the EVM precompile and Go
// modules do: no transaction message vouches for sender.
func (f *xFixture) execUnsigned(t *testing.T, sender, contract sdk.AccAddress, msgs ...wvm.SubMsg) error {
	t.Helper()
	bz, err := json.Marshal(msgs)
	require.NoError(t, err)
	cache, _ := f.ctx.CacheContext()
	_, err = f.keepers.ContractKeeper.Execute(cache, contract, sender, bz, nil)
	return err
}

func (f *xFixture) balance(addr sdk.AccAddress, denom string) int64 {
	return f.keepers.BankKeeper.GetBalance(f.ctx, addr, denom).Amount.Int64()
}

func mintOp(denom string, amount int64, to sdk.AccAddress) XMsg {
	return XMsg{Mint: &XMint{Denom: denom, Amount: sdkmath.NewInt(amount), To: to.String()}}
}

func TestXGrantMintBurn(t *testing.T) {
	f := newXFixture(t)
	// Registered but without a grant: default deny.
	err := f.exec(t, f.ctx, f.user, f.system, custom(t, mintOp("tf/a", 5, f.user)))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)

	f.grant(t, XGrant{Module: xTestModule, Mint: []string{"tf/*"}, Burn: []string{"tf/a"}, BurnFromAny: []string{"tf/a"}})
	require.NoError(t, f.exec(t, f.ctx, f.user, f.system, custom(t, mintOp("tf/a", 5, f.user))))
	require.EqualValues(t, 5, f.balance(f.user, "tf/a"))
	require.EqualValues(t, 5, f.keepers.BankKeeper.GetSupply(f.ctx, "tf/a").Amount.Int64())

	for name, msg := range map[string]XMsg{
		"denom outside grant": mintOp("unibi", 5, f.user),
		"mint to module":      mintOp("tf/a", 5, authtypes.NewModuleAddress(xTestModule)),
		"burn outside grant":  {Burn: &XBurn{Denom: "tf/b", Amount: sdkmath.NewInt(1)}},
		"burn from module": {Burn: &XBurn{
			Denom: "tf/a", Amount: sdkmath.NewInt(1), From: authtypes.NewModuleAddress(xTestModule).String(),
		}},
		"send without grant": {SendFromModule: &XSendFromModule{To: f.user.String(), Amount: sdk.NewCoins(sdk.NewInt64Coin("tf/a", 1))}},
	} {
		err := f.exec(t, f.ctx, f.user, f.system, custom(t, msg))
		require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, name)
	}

	// Burn from the contract and, as token admins do, from another account.
	require.NoError(t, f.exec(t, f.ctx, f.user, f.system,
		custom(t, mintOp("tf/a", 2, f.system)),
		custom(t, XMsg{Burn: &XBurn{Denom: "tf/a", Amount: sdkmath.NewInt(2)}}),
		custom(t, XMsg{Burn: &XBurn{Denom: "tf/a", Amount: sdkmath.NewInt(3), From: f.user.String()}}),
	))
	require.EqualValues(t, 0, f.balance(f.system, "tf/a"))
	require.EqualValues(t, 2, f.balance(f.user, "tf/a"))
	require.EqualValues(t, 2, f.keepers.BankKeeper.GetSupply(f.ctx, "tf/a").Amount.Int64())

	// Burn alone covers only the contract's own balance.
	f.grant(t, XGrant{Module: xTestModule, Burn: []string{"tf/a"}})
	err = f.exec(t, f.ctx, f.user, f.system, custom(t, XMsg{Burn: &XBurn{Denom: "tf/a", Amount: sdkmath.NewInt(1), From: f.user.String()}}))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	require.EqualValues(t, 2, f.balance(f.user, "tf/a"))

	// A module account without the Minter permission errors instead of panicking.
	f.grant(t, XGrant{Module: types.ModuleName, Mint: []string{"tf/a"}})
	err = f.exec(t, f.ctx, f.user, f.system, custom(t, mintOp("tf/a", 1, f.user)))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)

	// Malformed messages are rejected.
	for _, raw := range []string{`{"mint":{},"burn":{}}`, `{"unknown":{}}`, `{}`} {
		msg := wvm.SubMsg{Msg: wvm.CosmosMsg{Custom: json.RawMessage(raw)}, ReplyOn: wvm.ReplyNever}
		require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system, msg), types.ErrUnknownMsg, raw)
	}
}

func TestXGrantUnauthorizedSenders(t *testing.T) {
	f := newXFixture(t)
	f.grant(t, XGrant{Module: xTestModule, Mint: []string{"tf/a"}})
	// An ordinary contract has no grants, also when the system contract calls
	// it, and keeps the unknown-message error it got before grants existed.
	err := f.exec(t, f.ctx, f.user, f.plain, custom(t, mintOp("tf/a", 1, f.user)))
	require.ErrorIs(t, err, types.ErrUnknownMsg)
	err = f.exec(t, f.ctx, f.user, f.system, execMsg(t, f.plain, custom(t, mintOp("tf/a", 1, f.user))))
	require.ErrorIs(t, err, types.ErrUnknownMsg)
	require.EqualValues(t, 0, f.balance(f.user, "tf/a"))

	// The grant belongs to the system contract, whoever calls it.
	require.NoError(t, f.exec(t, f.ctx, f.user, f.plain, execMsg(t, f.system, custom(t, mintOp("tf/a", 1, f.user)))))
	require.EqualValues(t, 1, f.balance(f.user, "tf/a"))

	// Unregistered roles cannot hold grants; bad patterns are refused.
	require.Error(t, f.keepers.WasmKeeper.SetXGrant(f.ctx, "x/other", XGrant{}))
	require.Error(t, f.keepers.WasmKeeper.SetXGrant(f.ctx, xTestRole, XGrant{Mint: []string{"tf/a"}}))
	require.Error(t, f.keepers.WasmKeeper.SetXGrant(f.ctx, xTestRole, XGrant{Module: xTestModule, Mint: []string{"*"}}))
	require.Error(t, f.keepers.WasmKeeper.SetXGrant(f.ctx, xTestRole, XGrant{Module: xTestModule, Burn: []string{"*"}}))
	require.Error(t, f.keepers.WasmKeeper.SetXGrant(f.ctx, xTestRole, XGrant{Module: xTestModule, BurnFromAny: []string{"*"}}))
	require.Error(t, f.keepers.WasmKeeper.SetXGrant(f.ctx, xTestRole, XGrant{Module: "x-mint-adapter", SendFromModule: true}))
	// Metadata alone may cover every denom.
	require.NoError(t, f.keepers.WasmKeeper.SetXGrant(f.ctx, xTestRole, XGrant{Metadata: []string{"*"}}))
}

func TestXGrantSpend(t *testing.T) {
	f := newXFixture(t)
	f.grant(t, XGrant{Module: xTestModule, SendFromModule: true, SendFromCaller: true})
	f.keepers.Faucet.Fund(f.ctx, authtypes.NewModuleAddress(xTestModule), sdk.NewInt64Coin("unibi", 50))
	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 10))
	other := f.keepers.Faucet.NewFundedRandomAccount(f.ctx, sdk.NewInt64Coin("unibi", 1000))

	require.NoError(t, f.exec(t, f.ctx, f.user, f.system,
		custom(t, XMsg{SendFromModule: &XSendFromModule{To: other.String(), Amount: coins}})))
	require.EqualValues(t, 1010, f.balance(other, "unibi"))

	// An unknown module account errors instead of panicking in the bank keeper.
	f.grant(t, XGrant{Module: "no_such_module", SendFromModule: true})
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system,
		custom(t, XMsg{SendFromModule: &XSendFromModule{To: other.String(), Amount: coins}})), sdkerrors.ErrUnauthorized)
	f.grant(t, XGrant{Module: xTestModule, SendFromModule: true, SendFromCaller: true})

	pull := custom(t, XMsg{SendFromCaller: &XSendFromCaller{From: f.user.String(), To: other.String(), Amount: coins}})
	// Another signer's call cannot pull the user's funds, even after the user
	// called the same contract in the same transaction.
	require.NoError(t, f.exec(t, f.ctx, f.user, f.system))
	require.ErrorIs(t, f.exec(t, f.ctx, other, f.system, pull), sdkerrors.ErrUnauthorized)
	// No transaction message vouches for the sender.
	require.ErrorIs(t, f.execUnsigned(t, f.user, f.system, pull), sdkerrors.ErrUnauthorized)
	// Reached through another contract the user called.
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.plain, execMsg(t, f.system, pull)), sdkerrors.ErrUnauthorized)
	require.EqualValues(t, 1000, f.balance(f.user, "unibi"))

	require.NoError(t, f.exec(t, f.ctx, f.user, f.system, pull))
	require.EqualValues(t, 990, f.balance(f.user, "unibi"))
	require.EqualValues(t, 1020, f.balance(other, "unibi"))
}

func TestXGrantRepliesAndRollback(t *testing.T) {
	f := newXFixture(t)
	f.grant(t, XGrant{Module: xTestModule, Mint: []string{"tf/a"}, SendFromCaller: true})
	other := sdk.AccAddress("x_grant_test_other__")

	// The plain contract calls the system contract in a submessage that
	// mints, then fails. The mint is rolled back and the reply sees the error.
	inner := execMsg(t, f.system,
		custom(t, mintOp("tf/a", 7, f.user)),
		custom(t, mintOp("unibi", 1, f.user)),
	)
	inner.ID, inner.ReplyOn = 1, wvm.ReplyError
	require.NoError(t, f.exec(t, f.ctx, f.user, f.plain, inner))
	require.Len(t, f.got, 1)
	require.NotEmpty(t, f.got[0].Result.Err)
	require.EqualValues(t, 0, f.balance(f.user, "tf/a"))

	// A reply runs in the system contract's own frame: it keeps its grants
	// and the direct call from the signer.
	ok := custom(t, mintOp("tf/a", 3, f.user))
	ok.ID, ok.ReplyOn = 2, wvm.ReplySuccess
	f.replies[2] = []wvm.SubMsg{custom(t, XMsg{SendFromCaller: &XSendFromCaller{
		From: f.user.String(), To: other.String(), Amount: sdk.NewCoins(sdk.NewInt64Coin("tf/a", 3)),
	}})}
	require.NoError(t, f.exec(t, f.ctx, f.user, f.system, ok))
	require.Len(t, f.got, 2)
	require.EqualValues(t, 0, f.balance(f.user, "tf/a"))
	require.EqualValues(t, 3, f.balance(other, "tf/a"))

	// A failure in the reply undoes the whole call.
	f.replies[2] = []wvm.SubMsg{custom(t, mintOp("unibi", 1, f.user))}
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system, ok), sdkerrors.ErrUnauthorized)
	require.EqualValues(t, 0, f.balance(f.user, "tf/a"))
	require.EqualValues(t, 3, f.keepers.BankKeeper.GetSupply(f.ctx, "tf/a").Amount.Int64())
}

func TestXGrantKeepsCallbacks(t *testing.T) {
	f := newXFixture(t)
	var applied []string
	apply := func(_ sdk.Context, raw json.RawMessage) error { applied = append(applied, string(raw)); return nil }
	msg, err := json.Marshal([]wvm.SubMsg{custom(t, map[string]any{"tick": map[string]any{}})})
	require.NoError(t, err)
	_, err = f.keepers.WasmKeeper.ExecuteXCallback(f.ctx, xTestRole, f.user, msg, 1_000_000, apply)
	require.NoError(t, err)
	require.Equal(t, []string{`{"tick":{}}`}, applied)
}

func TestXQueryRouter(t *testing.T) {
	f := newXFixture(t)
	other := f.plain
	k := f.keepers.WasmKeeper
	fallback := QueryPlugins{Custom: func(sdk.Context, json.RawMessage) ([]byte, error) { return []byte(`"fallback"`), nil }}
	router := NewXQueryRouter(k, map[string]CustomQuerier{
		xTestRole: func(_ sdk.Context, raw json.RawMessage) ([]byte, error) { return raw, nil },
	})(fallback)
	req := wvm.QueryRequest{Custom: json.RawMessage(`{"ping":{}}`)}

	got, err := router.HandleQuery(f.ctx, f.system, req)
	require.NoError(t, err)
	require.JSONEq(t, `{"ping":{}}`, string(got))

	got, err = router.HandleQuery(f.ctx, other, req)
	require.NoError(t, err)
	require.JSONEq(t, `"fallback"`, string(got))

	// A registered role with no querier is denied.
	require.NoError(t, k.RegisterXContract(f.ctx, "x/other", other))
	_, err = router.HandleQuery(f.ctx, other, req)
	require.ErrorAs(t, err, new(wvm.UnsupportedRequest))
}

func TestXGrantActAsModule(t *testing.T) {
	f := newXFixture(t)
	module := authtypes.NewModuleAddress(xTestModule)
	f.keepers.Faucet.Fund(f.ctx, module, sdk.NewInt64Coin("unibi", 50))
	other := sdk.AccAddress("x_grant_test_other__")
	send := custom(t, XMsg{AsModule: &XAsModule{Msg: wvm.CosmosMsg{Bank: &wvm.BankMsg{Send: &wvm.SendMsg{
		ToAddress: other.String(), Amount: wvm.Coins{{Denom: "unibi", Amount: "10"}},
	}}}}})
	call := execMsg(t, f.plain)
	asModuleCall := custom(t, XMsg{AsModule: &XAsModule{Msg: call.Msg}})

	f.grant(t, XGrant{Module: xTestModule, SendFromModule: true})
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system, send), sdkerrors.ErrUnauthorized)
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.plain, send), types.ErrUnknownMsg)

	f.grant(t, XGrant{Module: xTestModule, ActAsModule: true})
	require.NoError(t, f.exec(t, f.ctx, f.user, f.system, send))
	require.EqualValues(t, 10, f.balance(other, "unibi"))
	require.EqualValues(t, 40, f.balance(module, "unibi"))

	// The called contract sees the module account as its sender.
	f.senders = nil
	require.NoError(t, f.exec(t, f.ctx, f.user, f.system, asModuleCall))
	require.Equal(t, []string{f.user.String(), module.String()}, f.senders)

	// Custom messages cannot be wrapped, so grants never chain.
	wrapped := custom(t, map[string]any{"as_module": map[string]any{"msg": map[string]any{"custom": mintOp("tf/a", 1, f.user)}}})
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system, wrapped), sdkerrors.ErrUnauthorized)
}

func TestXGrantDenomMetadata(t *testing.T) {
	f := newXFixture(t)
	f.grant(t, XGrant{Metadata: []string{"tf/*"}})
	meta := func(base string) wvm.SubMsg {
		return custom(t, map[string]any{"set_denom_metadata": map[string]any{"metadata": map[string]any{
			"base": base, "display": base, "name": "A", "symbol": "A",
			"denom_units": []map[string]any{{"denom": base, "exponent": 0}},
		}}})
	}
	require.NoError(t, f.exec(t, f.ctx, f.user, f.system, meta("tf/a")))
	got, ok := f.keepers.BankKeeper.GetDenomMetaData(f.ctx, "tf/a")
	require.True(t, ok)
	require.Equal(t, "A", got.Symbol)
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system, meta("unibi")), sdkerrors.ErrUnauthorized)
	bad := custom(t, map[string]any{"set_denom_metadata": map[string]any{"metadata": map[string]any{"base": "tf/b"}}})
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system, bad), types.ErrInvalid)
}

func TestXGrantBurnFromSignedCaller(t *testing.T) {
	f := newXFixture(t)
	burn := custom(t, XMsg{Burn: &XBurn{Denom: "unibi", Amount: sdkmath.NewInt(4), From: f.user.String()}})
	f.grant(t, XGrant{Module: xTestModule})
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system, burn), sdkerrors.ErrUnauthorized)

	// Any denom, but only the signer's own coins through a direct call.
	f.grant(t, XGrant{Module: xTestModule, SendFromCaller: true})
	other := f.keepers.Faucet.NewFundedRandomAccount(f.ctx, sdk.NewInt64Coin("unibi", 1))
	require.ErrorIs(t, f.exec(t, f.ctx, other, f.system, burn), sdkerrors.ErrUnauthorized)
	require.NoError(t, f.exec(t, f.ctx, f.user, f.system, burn))
	require.EqualValues(t, 996, f.balance(f.user, "unibi"))
}

// baseMessenger is ud/rome-base's custom message handling: lifecycle
// callbacks only.
type baseMessenger struct{ next Messenger }

func (b baseMessenger) DispatchMsg(ctx sdk.Context, actor sdk.AccAddress, port string, msg wvm.CosmosMsg) ([]sdk.Event, [][]byte, error) {
	if msg.Custom != nil {
		return nil, nil, DispatchXMessage(ctx, actor, msg.Custom)
	}
	return b.next.DispatchMsg(ctx, actor, port, msg)
}

func TestXGrantNoRoleMatchesBase(t *testing.T) {
	type result struct {
		code        uint32
		codespace   string
		gas         uint64
		callbackGas uint64
		message     string
	}
	run := func(base, inCallback bool) result {
		f := newXFixtureOn(t, base)
		ctx := f.ctx.WithGasMeter(sdk.NewGasMeter(10_000_000))
		mint := custom(t, mintOp("tf/a", 1, f.user))
		var err error
		var callbackGas uint64
		if inCallback {
			msg, merr := json.Marshal([]wvm.SubMsg{execMsg(t, f.plain, mint)})
			require.NoError(t, merr)
			apply := func(sdk.Context, json.RawMessage) error { return nil }
			callbackGas, err = f.keepers.WasmKeeper.ExecuteXCallback(ctx, xTestRole, f.user, msg, 1_000_000, apply)
		} else {
			err = f.exec(t, ctx, f.user, f.plain, mint)
		}
		require.Error(t, err)
		codespace, code, _ := sdkioerrors.ABCIInfo(err, false)
		return result{code, codespace, ctx.GasMeter().GasConsumed(), callbackGas, err.Error()}
	}
	for _, inCallback := range []bool{false, true} {
		require.Equal(t, run(true, inCallback), run(false, inCallback), "in callback: %v", inCallback)
	}

	// A registered role uses the grant decoder outside a callback.
	// Its error includes the field name. Code, codespace and gas stay equal.
	roleRun := func(base bool) result {
		f := newXFixtureOn(t, base)
		ctx := f.ctx.WithGasMeter(sdk.NewGasMeter(10_000_000))
		msg := wvm.SubMsg{Msg: wvm.CosmosMsg{Custom: json.RawMessage(`{"mint_module":{"amount":"1"}}`)}, ReplyOn: wvm.ReplyNever}
		err := f.exec(t, ctx, f.user, f.system, msg)
		require.Error(t, err)
		codespace, code, _ := sdkioerrors.ABCIInfo(err, false)
		want := "dispatch: submessages: unknown message from the contract"
		if !base {
			want = `dispatch: submessages: json: unknown field "mint_module": unknown message from the contract`
		}
		require.EqualError(t, err, want)
		return result{code: code, codespace: codespace, gas: ctx.GasMeter().GasConsumed()}
	}
	require.Equal(t, roleRun(true), roleRun(false))
	require.EqualValues(t, types.ErrUnknownMsg.ABCICode(), run(true, false).code)
}

func TestXGrantGenesisRoundTrip(t *testing.T) {
	f := newXFixture(t)
	grant := XGrant{Module: xTestModule, Mint: []string{"tf/*"}, Metadata: []string{"tf/a"}, ActAsModule: true}
	f.grant(t, grant)
	exported := ExportGenesis(f.ctx, f.keepers.WasmKeeper)
	require.NoError(t, exported.ValidateBasic())
	byAddr := map[string]types.Contract{}
	for _, c := range exported.Contracts {
		byAddr[c.ContractAddress] = c
	}
	require.Equal(t, &grant, byAddr[f.system.String()].XGrant)
	require.Nil(t, byAddr[f.plain.String()].XGrant)

	bz, err := f.keepers.WasmKeeper.cdc.MarshalJSON(exported)
	require.NoError(t, err)
	var imported types.GenesisState
	require.NoError(t, f.keepers.WasmKeeper.cdc.UnmarshalJSON(bz, &imported))
	ctx, dst := CreateTestInput(t, false, AvailableCapabilities, WithWasmEngine(f.engine))
	_, err = InitGenesis(ctx, dst.WasmKeeper, imported)
	require.NoError(t, err)
	require.Equal(t, grant, dst.WasmKeeper.XGrantOf(ctx, xTestRole))
	require.Equal(t, exported.Contracts, ExportGenesis(ctx, dst.WasmKeeper).Contracts)

	// A grant without a role is invalid genesis.
	for i, c := range exported.Contracts {
		if c.XRole != "" {
			exported.Contracts[i].XRole = ""
		}
	}
	require.ErrorIs(t, exported.ValidateBasic(), types.ErrInvalid)
}

func TestXGrantAdapterSigner(t *testing.T) {
	f := newXFixture(t)
	f.grant(t, XGrant{SendFromCaller: true})
	other := sdk.AccAddress("x_grant_test_other__")
	pull := func(from sdk.AccAddress) wvm.SubMsg {
		return custom(t, XMsg{SendFromCaller: &XSendFromCaller{
			From: from.String(), To: other.String(), Amount: sdk.NewCoins(sdk.NewInt64Coin("unibi", 5)),
		}})
	}
	run := func(ctx sdk.Context, caller sdk.AccAddress, msgs ...wvm.SubMsg) error {
		bz, err := json.Marshal(msgs)
		require.NoError(t, err)
		cache, commit := ctx.CacheContext()
		if _, err = f.keepers.WasmKeeper.ExecuteXWithSigner(cache, xTestRole, caller, bz, nil); err == nil {
			commit()
		}
		return err
	}
	// No transaction message names the system contract: the adapter's signer
	// is enough, but only for that signer.
	require.NoError(t, run(f.ctx, f.user, pull(f.user)))
	require.EqualValues(t, 995, f.balance(f.user, "unibi"))
	stranger := f.keepers.Faucet.NewFundedRandomAccount(f.ctx, sdk.NewInt64Coin("unibi", 100))
	require.ErrorIs(t, run(f.ctx, f.user, pull(stranger)), sdkerrors.ErrUnauthorized)

	// A failed call writes nothing, even if the adapter goes on.
	bz, err := json.Marshal([]wvm.SubMsg{pull(f.user), pull(stranger)})
	require.NoError(t, err)
	_, err = f.keepers.WasmKeeper.ExecuteXWithSigner(f.ctx, xTestRole, f.user, bz, nil)
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	require.EqualValues(t, 995, f.balance(f.user, "unibi"))

	// Not inherited: the system contract calls itself through another
	// contract, which reaches it as a nested call.
	require.ErrorIs(t, run(f.ctx, f.user, execMsg(t, f.plain, execMsg(t, f.system, pull(f.user)))), sdkerrors.ErrUnauthorized)

	// A contract's message that reaches the adapter starts a fresh frame: the
	// contract itself is the verified signer.
	nested := f.ctx.WithValue(xNestedKey{}, true)
	f.keepers.Faucet.Fund(f.ctx, f.plain, sdk.NewInt64Coin("unibi", 10))
	require.NoError(t, run(nested, f.plain, pull(f.plain)))
	require.EqualValues(t, 5, f.balance(f.plain, "unibi"))
	require.EqualValues(t, 10, f.balance(other, "unibi"))
}

func TestXQueryRoleAddress(t *testing.T) {
	f := newXFixture(t)
	k := f.keepers.WasmKeeper
	require.NoError(t, k.RegisterXContract(f.ctx, "x/other", f.plain))
	fallback := QueryPlugins{Custom: func(sdk.Context, json.RawMessage) ([]byte, error) { return []byte(`"fallback"`), nil }}
	// Neither role has its own querier.
	router := NewXQueryRouter(k, nil)(fallback)
	query := func(caller sdk.AccAddress, role string) string {
		got, err := router.HandleQuery(f.ctx, caller, wvm.QueryRequest{
			Custom: json.RawMessage(`{"x_contract":{"role":"` + role + `"}}`),
		})
		require.NoError(t, err)
		return string(got)
	}
	require.Equal(t, `"`+f.plain.String()+`"`, query(f.system, "x/other"))
	require.Equal(t, `"`+f.system.String()+`"`, query(f.plain, xTestRole))
	require.Equal(t, `null`, query(f.system, "x/missing"))
	// Accounts without a role keep the old path.
	require.Equal(t, `"fallback"`, query(f.user, xTestRole))
	// Other custom queries from a role without a querier are still denied.
	_, err := router.HandleQuery(f.ctx, f.system, wvm.QueryRequest{Custom: json.RawMessage(`{"ping":{}}`)})
	require.ErrorAs(t, err, new(wvm.UnsupportedRequest))
}

func TestXRoleHandler(t *testing.T) {
	f := newXFixture(t)
	var got []string
	f.host.handlers = map[string]XRoleHandler{xTestRole: func(ctx sdk.Context, raw json.RawMessage) ([]byte, error) {
		nested, _ := ctx.Value(xNestedKey{}).(bool)
		require.True(t, nested, "contracts the handler calls are not direct calls")
		got = append(got, string(raw))
		if string(raw) == `{"staking":"fail"}` {
			f.keepers.Faucet.Fund(ctx, f.user, sdk.NewInt64Coin("unibi", 1))
			return nil, types.ErrInvalid
		}
		return []byte("done"), nil
	}}
	effect := wvm.SubMsg{ID: 1, Msg: wvm.CosmosMsg{Custom: json.RawMessage(`{"staking":[]}`)}, ReplyOn: wvm.ReplySuccess}
	require.NoError(t, f.exec(t, f.ctx, f.user, f.system, effect))
	require.Equal(t, []string{`{"staking":[]}`}, got)
	require.Len(t, f.got, 1)
	require.Equal(t, []byte("done"), f.got[0].Result.Ok.Data)

	// Grant operations still go to the grant checks, not the handler.
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system, custom(t, mintOp("tf/a", 1, f.user))), sdkerrors.ErrUnauthorized)
	require.Len(t, got, 1)

	// Other contracts never reach the handler.
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.plain, effect), types.ErrUnknownMsg)
	require.Len(t, got, 1)

	// A handler error rolls back what the handler wrote.
	fail := wvm.SubMsg{Msg: wvm.CosmosMsg{Custom: json.RawMessage(`{"staking":"fail"}`)}, ReplyOn: wvm.ReplyNever}
	require.ErrorIs(t, f.exec(t, f.ctx, f.user, f.system, fail), types.ErrInvalid)
	require.EqualValues(t, 1000, f.balance(f.user, "unibi"))
}
