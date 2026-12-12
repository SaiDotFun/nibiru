package wasmext

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	upgradekeeper "github.com/NibiruChain/nibiru/v2/x/upgrade/keeper"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

const softwareUpgradeURL = "/cosmos.upgrade.v1beta1.MsgSoftwareUpgrade"

type govTestRouter func(sdk.Msg) baseapp.MsgServiceHandler

func (r govTestRouter) Handler(msg sdk.Msg) baseapp.MsgServiceHandler { return r(msg) }

type govTestMessenger func(sdk.Context, sdk.AccAddress, string, wvm.CosmosMsg) ([]sdk.Event, [][]byte, error)

func (m govTestMessenger) DispatchMsg(ctx sdk.Context, addr sdk.AccAddress, port string, msg wvm.CosmosMsg) ([]sdk.Event, [][]byte, error) {
	return m(ctx, addr, port, msg)
}

type govTestEntry struct {
	TypeURL string `json:"type_url"`
	Value   []byte `json:"value"`
}

func govUpgrade(t *testing.T, authority, name string, height int64) govTestEntry {
	t.Helper()
	upgrade := upgradetypes.MsgSoftwareUpgrade{
		Authority: authority,
		Plan:      upgradetypes.Plan{Name: name, Height: height},
	}
	value, err := upgrade.Marshal()
	require.NoError(t, err)
	return govTestEntry{softwareUpgradeURL, value}
}

func govTestPending(t *testing.T, id uint64, msgs ...govTestEntry) []byte {
	t.Helper()
	raw, err := json.Marshal(struct {
		ProposalID uint64         `json:"proposal_id"`
		Msgs       []govTestEntry `json:"msgs"`
	}{id, msgs})
	require.NoError(t, err)
	return raw
}

func govTestMessage(id uint64) wvm.CosmosMsg {
	return wvm.CosmosMsg{Custom: json.RawMessage(fmt.Sprintf(`{"gov_execute":{"proposal_id":%d}}`, id))}
}

func TestGovExecutionRejectsInvalidDispatch(t *testing.T) {
	addr := sdk.AccAddress(bytes.Repeat([]byte{1}, 32))
	other := sdk.AccAddress(bytes.Repeat([]byte{2}, 32))
	valid := govUpgrade(t, "", "next", 20)
	raw := govTestPending(t, 1, valid)
	ctx := sdk.Context{}.WithContext(context.Background())
	for _, tc := range []struct {
		name   string
		caller sdk.AccAddress
		bound  sdk.AccAddress
		msg    wvm.CosmosMsg
		raw    []byte
		err    string
	}{
		{"wrong caller", other, addr, govTestMessage(1), raw, "requires the bound contract"},
		{"empty binding", nil, nil, govTestMessage(1), raw, "requires the bound contract"},
		{"zero binding", make(sdk.AccAddress, 32), make(sdk.AccAddress, 32), govTestMessage(1), raw, "requires the bound contract"},
		{"wrong ID", addr, addr, govTestMessage(2), raw, "does not match proposal ID"},
		{"zero ID", addr, addr, govTestMessage(0), raw, "invalid gov_execute proposal ID"},
		{"string ID", addr, addr, wvm.CosmosMsg{Custom: json.RawMessage(`{"gov_execute":{"proposal_id":"1"}}`)}, raw, "invalid gov_execute proposal ID"},
		{"duplicate ID", addr, addr, wvm.CosmosMsg{Custom: json.RawMessage(`{"gov_execute":{"proposal_id":1,"proposal_id":1}}`)}, raw, "invalid gov_execute message"},
		{"extra field", addr, addr, wvm.CosmosMsg{Custom: json.RawMessage(`{"gov_execute":{"proposal_id":1,"authority":"gov"}}`)}, raw, "invalid gov_execute proposal ID"},
		{"mixed variants", addr, addr, wvm.CosmosMsg{Custom: govTestMessage(1).Custom, Bank: &wvm.BankMsg{}}, raw, "invalid gov_execute message"},
		{"record absent", addr, addr, govTestMessage(1), nil, "no pending governance dispatch"},
		{"duplicate raw field", addr, addr, govTestMessage(1), []byte(`{"proposal_id":1,"proposal_id":1,"msgs":[]}`), "invalid pending governance dispatch"},
		{"wrong type", addr, addr, govTestMessage(1), govTestPending(t, 1, govTestEntry{"/cosmos.upgrade.v1beta1.MsgCancelUpgrade", valid.Value}), "only accepts MsgSoftwareUpgrade"},
		{"wrong authority", addr, addr, govTestMessage(1), govTestPending(t, 1, govUpgrade(t, other.String(), "next", 20)), "invalid software upgrade authority"},
		{"invalid plan", addr, addr, govTestMessage(1), govTestPending(t, 1, govUpgrade(t, "", "next", 0)), "height"},
		{"byte array instead of base64", addr, addr, govTestMessage(1), []byte(`{"proposal_id":1,"msgs":[{"type_url":"` + softwareUpgradeURL + `","value":[1,2]}]}`), "invalid governance dispatch message value"},
		{"invalid proto", addr, addr, govTestMessage(1), govTestPending(t, 1, govTestEntry{softwareUpgradeURL, []byte{0xff}}), "invalid MsgSoftwareUpgrade protobuf"},
		{"empty batch", addr, addr, govTestMessage(1), govTestPending(t, 1), "invalid governance dispatch batch size"},
		{"oversized batch", addr, addr, govTestMessage(1), govTestPending(t, 1, valid, valid, valid, valid, valid, valid, valid, valid, valid), "invalid governance dispatch batch size"},
		{"oversized message", addr, addr, govTestMessage(1), govTestPending(t, 1, govTestEntry{softwareUpgradeURL, make([]byte, 16*1024+1)}), "invalid governance dispatch message value"},
		{"oversized record", addr, addr, govTestMessage(1), []byte(strings.Repeat(" ", maxPendingDispatchBytes+1)), "invalid pending governance dispatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := WrapGovExecution(nil, govTestRouter(func(sdk.Msg) baseapp.MsgServiceHandler {
				t.Fatal("invalid dispatch reached SDK router")
				return nil
			}), func(sdk.Context) sdk.AccAddress { return tc.bound }, func(_ sdk.Context, addr sdk.AccAddress, key []byte) []byte {
				require.NotEqual(t, "requires the bound contract", tc.err)
				require.Equal(t, tc.bound, addr)
				require.Equal(t, []byte("pending_dispatch_v1"), key)
				return tc.raw
			})
			events, data, err := m.DispatchMsg(ctx, tc.caller, "", tc.msg)
			require.ErrorContains(t, err, tc.err)
			require.Empty(t, events)
			require.Empty(t, data)
		})
	}
}

func TestGovExecutionDelegatesOtherMessages(t *testing.T) {
	ctx := sdk.Context{}
	addr := sdk.AccAddress{1}
	for _, msg := range []wvm.CosmosMsg{
		{Bank: &wvm.BankMsg{}},
		{Stargate: &wvm.StargateMsg{TypeURL: softwareUpgradeURL}},
		{Custom: json.RawMessage(`{"other":{}}`)},
	} {
		wantEvents := []sdk.Event{sdk.NewEvent("delegated")}
		wantData := [][]byte{[]byte("data")}
		wantErr := fmt.Errorf("original messenger result")
		m := WrapGovExecution(govTestMessenger(func(gotCtx sdk.Context, gotAddr sdk.AccAddress, port string, gotMsg wvm.CosmosMsg) ([]sdk.Event, [][]byte, error) {
			require.Equal(t, ctx, gotCtx)
			require.Equal(t, addr, gotAddr)
			require.Equal(t, "port", port)
			require.Equal(t, msg, gotMsg)
			return wantEvents, wantData, wantErr
		}), nil, nil, nil)
		events, data, err := m.DispatchMsg(ctx, addr, "port", msg)
		require.Equal(t, wantEvents, events)
		require.Equal(t, wantData, data)
		require.ErrorIs(t, err, wantErr)
	}
}

func TestGovExecutionRoutesRealUpgradeWithAtomicSubmessage(t *testing.T) {
	key := sdk.NewKVStoreKey(upgradetypes.StoreKey)
	ctx := testutil.DefaultContext(key, sdk.NewTransientStoreKey("test_transient")).WithBlockHeight(10)
	ctx = ctx.WithGasMeter(sdk.NewGasMeter(10_000_000))
	addr := sdk.AccAddress{1}
	authority := authtypes.NewModuleAddress("gov").String()
	interfaces := codectypes.NewInterfaceRegistry()
	upgradetypes.RegisterInterfaces(interfaces)
	upgrades := upgradekeeper.NewKeeper(nil, key, codec.NewProtoCodec(interfaces), t.TempDir(), nil, authority)
	router := baseapp.NewMsgServiceRouter()
	router.SetInterfaceRegistry(interfaces)
	upgradetypes.RegisterMsgServer(router, upgradekeeper.NewMsgServerImpl(upgrades))

	before := upgradetypes.Plan{Name: "original", Height: 15}
	require.NoError(t, upgrades.ScheduleUpgrade(ctx, before))
	raw := govTestPending(t, 1, govUpgrade(t, "", "next", 20), govUpgrade(t, authority, "past", 9))
	var m wasmkeeper.Messenger
	m = WrapGovExecution(nil, govTestRouter(func(msg sdk.Msg) baseapp.MsgServiceHandler {
		return func(subCtx sdk.Context, msg sdk.Msg) (*sdk.Result, error) {
			upgrade := msg.(*upgradetypes.MsgSoftwareUpgrade)
			require.Equal(t, authority, upgrade.Authority)
			require.Equal(t, uint64(2_000_000), subCtx.GasMeter().Limit())
			_, _, err := m.DispatchMsg(subCtx, addr, "", govTestMessage(2))
			require.ErrorContains(t, err, "nested governance dispatch")
			if upgrade.Plan.Name == "past" {
				plan, found := upgrades.GetUpgradePlan(subCtx)
				require.True(t, found)
				require.Equal(t, "next", plan.Name)
			}
			result, err := router.Handler(msg)(subCtx, msg)
			if err == nil {
				result.Events = append(result.Events, sdk.Events{sdk.NewEvent("scheduled")}.ToABCIEvents()...)
			}
			return result, err
		}
	}), func(sdk.Context) sdk.AccAddress { return addr }, func(sdk.Context, sdk.AccAddress, []byte) []byte {
		return raw
	})
	limit := uint64(2_000_000)
	dispatcher := wasmkeeper.NewMessageDispatcher(m, nil)
	dispatch := func() error {
		_, err := dispatcher.DispatchSubmessages(ctx, addr, "", []wvm.SubMsg{{
			ID: 1, Msg: govTestMessage(1), GasLimit: &limit, ReplyOn: wvm.ReplyNever,
		}})
		return err
	}

	require.ErrorContains(t, dispatch(), "cannot be scheduled in the past")
	plan, found := upgrades.GetUpgradePlan(ctx)
	require.True(t, found)
	require.Equal(t, before, plan)
	require.Empty(t, ctx.EventManager().Events())

	raw = govTestPending(t, 1, govUpgrade(t, "", "next", 20), govUpgrade(t, authority, "last", 25))
	require.NoError(t, dispatch())
	plan, found = upgrades.GetUpgradePlan(ctx)
	require.True(t, found)
	require.Equal(t, "last", plan.Name)
	require.Len(t, ctx.EventManager().Events(), 2)

	raw = nil // The contract reply removes the pending record after a completed attempt.
	require.ErrorContains(t, dispatch(), "no pending governance dispatch")
}

func TestGovExecutionAggregateLimit(t *testing.T) {
	const messageBytes = 16 * 1024
	upgrade := upgradetypes.MsgSoftwareUpgrade{
		Plan: upgradetypes.Plan{Name: "next", Height: 20, Info: strings.Repeat("x", messageBytes-100)},
	}
	upgrade.Plan.Info += strings.Repeat("x", messageBytes-upgrade.Size())
	value, err := upgrade.Marshal()
	require.NoError(t, err)
	require.Len(t, value, messageBytes)
	entry := govTestEntry{softwareUpgradeURL, value}
	raw := govTestPending(t, 1, entry, entry, entry, entry, entry)

	addr := sdk.AccAddress{1}
	routed := 0
	m := WrapGovExecution(nil, govTestRouter(func(sdk.Msg) baseapp.MsgServiceHandler {
		return func(sdk.Context, sdk.Msg) (*sdk.Result, error) {
			routed++
			return &sdk.Result{}, nil
		}
	}), func(sdk.Context) sdk.AccAddress { return addr }, func(sdk.Context, sdk.AccAddress, []byte) []byte {
		return raw
	})
	ctx := sdk.Context{}.WithContext(context.Background())
	_, _, err = m.DispatchMsg(ctx, addr, "", govTestMessage(1))
	require.NoError(t, err)
	require.Equal(t, 5, routed)

	// Redistribute the last 16 KiB across two valid protobuf messages, then add one byte.
	extra := govUpgrade(t, "", "extra", 20)
	upgrade.Plan.Info = upgrade.Plan.Info[:len(upgrade.Plan.Info)-len(extra.Value)+1]
	value, err = upgrade.Marshal()
	require.NoError(t, err)
	require.Equal(t, messageBytes+1, len(value)+len(extra.Value))
	raw = govTestPending(t, 1, entry, entry, entry, entry, extra, govTestEntry{softwareUpgradeURL, value})
	routed = 0
	_, _, err = m.DispatchMsg(ctx, addr, "", govTestMessage(1))
	require.ErrorContains(t, err, "exceeds 80 KiB aggregate limit")
	require.Zero(t, routed)
}
