package keeper

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmtesting"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// TestResponseCases runs the cases that the Rust contract test harness
// (nibiru_std::multi_test) also runs, so the two cannot drift apart unnoticed.
func TestResponseCases(t *testing.T) {
	bz, err := os.ReadFile("../../../lib/nibiru-std/testdata/wasm_response_cases.json")
	require.NoError(t, err)
	var cases struct {
		Events []struct {
			Name           string
			Path           string
			Type           string
			Attributes     [][2]string
			Error          string
			WantType       string      `json:"want_type"`
			WantAttributes [][2]string `json:"want_attributes"`
		}
		ReplyEvents []struct {
			Name       string
			Message    string
			Attributes [][2]string
			Want       []replyEvent
		} `json:"reply_events"`
		RedactedErrors []struct {
			Failure string
			Error   string
		} `json:"redacted_errors"`
	}
	require.NoError(t, json.Unmarshal(bz, &cases))
	require.NotEmpty(t, cases.Events)
	require.NotEmpty(t, cases.ReplyEvents)
	require.NotEmpty(t, cases.RedactedErrors)

	contract := RandomAccountAddress(t)
	for _, tc := range cases.Events {
		t.Run(tc.Name, func(t *testing.T) {
			var attrs []wvm.EventAttribute
			for _, kv := range tc.Attributes {
				attrs = append(attrs, wvm.EventAttribute{Key: kv[0], Value: kv[1]})
			}

			var got sdk.Events
			var err error
			wantType := types.WasmModuleEventType
			if tc.Path == "root" {
				got, err = newWasmModuleEvent(attrs, contract)
			} else {
				require.Equal(t, "custom", tc.Path)
				wantType = types.CustomContractEventPrefix + tc.WantType
				got, err = newCustomEvents(wvm.Events{{Type: tc.Type, Attributes: attrs}}, contract)
			}
			if tc.Error != "" {
				require.ErrorIs(t, err, types.ErrInvalidEvent)
				require.EqualError(t, err, tc.Error+": "+types.ErrInvalidEvent.Error())
				return
			}
			require.NoError(t, err)

			want := []sdk.Attribute{
				sdk.NewAttribute(types.AttributeKeyContractAddr, contract.String()),
			}
			for _, kv := range tc.WantAttributes {
				want = append(want, sdk.NewAttribute(kv[0], kv[1]))
			}
			require.Equal(t, sdk.Events{sdk.NewEvent(wantType, want...)}, got)
		})
	}

	suite := newResponseSuite(t)
	for _, tc := range cases.ReplyEvents {
		t.Run("reply events "+tc.Name, func(t *testing.T) {
			suite.target = wvm.Response{}
			for _, kv := range tc.Attributes {
				suite.target.Attributes = append(suite.target.Attributes, wvm.EventAttribute{Key: kv[0], Value: kv[1]})
			}
			messages := map[string]wvm.CosmosMsg{
				"bank": {Bank: &wvm.BankMsg{Send: &wvm.SendMsg{
					ToAddress: suite.creator.String(),
					Amount:    wvm.Coins{wvm.NewCoin(1, "denom")},
				}}},
				"execute": suite.executeTarget(),
			}
			require.Contains(t, messages, tc.Message)
			result := suite.send(t, messages[tc.Message])
			require.Empty(t, result.Err)
			require.NotNil(t, result.Ok)

			want := []wvm.Event{}
			for _, event := range tc.Want {
				attrs := wvm.EventAttributes{}
				for _, kv := range event.Attributes {
					value := strings.ReplaceAll(kv[1], "{contract}", suite.targetAddr)
					attrs = append(attrs, wvm.EventAttribute{Key: kv[0], Value: value})
				}
				want = append(want, wvm.Event{Type: event.Type, Attributes: attrs})
			}
			require.Equal(t, want, []wvm.Event(result.Ok.Events))
		})
	}

	for _, tc := range cases.RedactedErrors {
		t.Run("redacted "+tc.Failure, func(t *testing.T) {
			require.Equal(t, tc.Error, suite.fail(t, tc.Failure))
		})
	}
}

// replyEvent reads an event written as [type, attributes].
type replyEvent struct {
	Type       string
	Attributes [][2]string
}

func (e *replyEvent) UnmarshalJSON(bz []byte) error {
	return json.Unmarshal(bz, &[]any{&e.Type, &e.Attributes})
}

// responseSuite has two contracts on a real keeper. Only the Wasm engine is
// mocked, so messages, queries and errors take the same path as on chain.
type responseSuite struct {
	ctx        sdk.Context
	keepers    TestKeepers
	engine     *wasmtesting.MockWasmEngine
	creator    sdk.AccAddress
	codeID     uint64
	callerAddr sdk.AccAddress
	targetAddr string
	// target is the response of the target contract.
	target wvm.Response
}

func newResponseSuite(t *testing.T) *responseSuite {
	s := &responseSuite{engine: &wasmtesting.MockWasmEngine{}}
	wasmtesting.MakeInstantiable(s.engine)
	s.ctx, s.keepers = CreateTestInput(t, false, AvailableCapabilities, WithWasmEngine(s.engine))
	caller := SeedNewContractInstance(t, s.ctx, s.keepers, s.engine)
	s.creator, s.codeID, s.callerAddr = caller.CreatorAddr, caller.CodeID, caller.Contract
	fundAccounts(t, s.ctx, s.keepers.AccountKeeper, s.keepers.BankKeeper, s.callerAddr, caller.InitialAmount)

	// The caller is the admin of the target, so that it can migrate it.
	target, _, err := s.keepers.ContractKeeper.Instantiate(s.ctx, s.codeID, s.creator, s.callerAddr, []byte(`{}`), "target", nil)
	require.NoError(t, err)
	s.targetAddr = target.String()
	return s
}

func (s *responseSuite) executeTarget() wvm.CosmosMsg {
	return wvm.CosmosMsg{Wasm: &wvm.WasmMsg{Execute: &wvm.ExecuteMsg{
		ContractAddr: s.targetAddr,
		Msg:          []byte(`{}`),
	}}}
}

// send executes the caller, which sends msg, and returns the result that the
// reply of the caller receives.
func (s *responseSuite) send(t *testing.T, msg wvm.CosmosMsg) wvm.SubMsgResult {
	var results []wvm.SubMsgResult
	s.engine.ReplyFn = func(_ wasmvm.Checksum, _ wvm.Env, reply wvm.Reply, _ wasmvm.KVStore, _ wasmvm.GoAPI, _ wasmvm.Querier, _ wasmvm.GasMeter, _ uint64, _ wvm.UFraction) (*wvm.Response, uint64, error) {
		results = append(results, reply.Result)
		return &wvm.Response{}, 0, nil
	}
	s.execute(t, func(wasmvm.Querier) *wvm.Response {
		return &wvm.Response{Messages: []wvm.SubMsg{{Msg: msg, ReplyOn: wvm.ReplyAlways}}}
	})
	require.Len(t, results, 1)
	return results[0]
}

// execute executes the caller with the given code. The target answers with
// s.target, or fails when s.target is empty.
func (s *responseSuite) execute(t *testing.T, caller func(wasmvm.Querier) *wvm.Response) {
	s.engine.ExecuteFn = func(_ wasmvm.Checksum, env wvm.Env, _ wvm.MessageInfo, _ []byte, _ wasmvm.KVStore, _ wasmvm.GoAPI, querier wasmvm.Querier, _ wasmvm.GasMeter, _ uint64, _ wvm.UFraction) (*wvm.Response, uint64, error) {
		if env.Contract.Address == s.callerAddr.String() {
			return caller(querier), 0, nil
		}
		if s.target.Attributes == nil && s.target.Events == nil {
			return nil, 0, errors.New("secret detail")
		}
		return &s.target, 0, nil
	}
	_, err := s.keepers.ContractKeeper.Execute(s.ctx, s.callerAddr, s.creator, []byte(`{}`), nil)
	require.NoError(t, err)
}

// fail causes the named failure from the caller and returns the error that the
// caller receives.
func (s *responseSuite) fail(t *testing.T, failure string) string {
	secret := errors.New("secret detail")
	msg := []byte(`{}`)
	s.target = wvm.Response{}
	switch failure {
	case "instantiate":
		s.engine.InstantiateFn = func(wasmvm.Checksum, wvm.Env, wvm.MessageInfo, []byte, wasmvm.KVStore, wasmvm.GoAPI, wasmvm.Querier, wasmvm.GasMeter, uint64, wvm.UFraction) (*wvm.Response, uint64, error) {
			return nil, 0, secret
		}
		return s.send(t, wvm.CosmosMsg{Wasm: &wvm.WasmMsg{Instantiate: &wvm.InstantiateMsg{CodeID: s.codeID, Msg: msg, Label: "probe"}}}).Err
	case "missing code":
		return s.send(t, wvm.CosmosMsg{Wasm: &wvm.WasmMsg{Instantiate: &wvm.InstantiateMsg{CodeID: s.codeID + 1, Msg: msg, Label: "probe"}}}).Err
	case "execute":
		return s.send(t, s.executeTarget()).Err
	case "migrate":
		s.engine.MigrateFn = func(wasmvm.Checksum, wvm.Env, []byte, wasmvm.KVStore, wasmvm.GoAPI, wasmvm.Querier, wasmvm.GasMeter, uint64, wvm.UFraction) (*wvm.Response, uint64, error) {
			return nil, 0, secret
		}
		return s.send(t, wvm.CosmosMsg{Wasm: &wvm.WasmMsg{Migrate: &wvm.MigrateMsg{ContractAddr: s.targetAddr, NewCodeID: s.codeID, Msg: msg}}}).Err
	case "event":
		s.target.Events = wvm.Events{{Type: "ab"}}
		return s.send(t, s.executeTarget()).Err
	case "missing contract":
		call := s.executeTarget()
		call.Wasm.Execute.ContractAddr = RandomAccountAddress(t).String()
		return s.send(t, call).Err
	case "query":
		s.engine.QueryFn = func(wasmvm.Checksum, wvm.Env, []byte, wasmvm.KVStore, wasmvm.GoAPI, wasmvm.Querier, wasmvm.GasMeter, uint64, wvm.UFraction) ([]byte, uint64, error) {
			return nil, 0, secret
		}
		var err error
		s.execute(t, func(querier wasmvm.Querier) *wvm.Response {
			_, err = querier.Query(wvm.QueryRequest{Wasm: &wvm.WasmQuery{Smart: &wvm.SmartQuery{ContractAddr: s.targetAddr, Msg: msg}}}, 1_000_000*types.DefaultGasMultiplier)
			return &wvm.Response{}
		})
		require.Error(t, err)
		return err.Error()
	default:
		t.Fatalf("unknown failure %q", failure)
		return ""
	}
}
