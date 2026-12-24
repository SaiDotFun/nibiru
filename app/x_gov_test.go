package app_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/wasmext"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/gov"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtestdata "github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	govProposalQuery = `{"proposal":{"proposal_id":1}}`
	govFinalize      = `{"finalize":{"proposal_id":1}}`
	govPendingKey    = "pending_dispatch_v1"
	govFinalizedKey  = "finalized_proposal_v1/1"
	govChildGasLimit = 2_000_000
	govHookGasLimit  = 20_000_000
)

var errGovTestReply = errors.New("test failure after x-gov reply")

func newGovFixtureApp(t *testing.T, options func(*app.NibiruApp) []wasmkeeper.Option) (*app.NibiruApp, sdk.Context) {
	t.Helper()
	db := tmdb.NewMemDB()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	chain := app.NewAppWithWasmOptionsForTest(log.NewNopLogger(), db, nil, true,
		sims.AppOptionsMap{flags.FlagHome: t.TempDir()}, options)
	now := time.Unix(1_800_000_000, 0).UTC()
	genesis := chain.DefaultGenesis()
	testapp.SetDefaultSudoGenesis(genesis)
	genesis[epochs.ModuleName] = chain.AppCodec().MustMarshalJSON(epochs.DefaultGenesisFromTime(now))
	genesis, err := testapp.GenesisStateWithSingleValidator(chain.AppCodec(), genesis)
	require.NoError(t, err)
	chain.InitChain(abci.RequestInitChain{
		Time: now, ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: govJSON(t, genesis),
	})
	header := cmtproto.Header{Height: 10, Time: now}
	ctx := chain.NewContext(false, header)
	header.ProposerAddress = testapp.FirstBlockProposer(chain, ctx)
	ctx = ctx.WithBlockHeader(header)
	require.True(t, chain.UpgradeKeeper.ContractActive(ctx))
	return chain, ctx
}

func govJSON(t *testing.T, value any) []byte {
	t.Helper()
	bz, err := json.Marshal(value)
	require.NoError(t, err)
	return bz
}

func govFixtureInstantiate(t *testing.T, chain *app.NibiruApp, ctx sdk.Context, sender sdk.AccAddress, code, initMsg []byte) sdk.AccAddress {
	t.Helper()
	store := &wasmtypes.MsgStoreCode{Sender: sender.String(), WASMByteCode: code}
	result, err := chain.MsgServiceRouter().Handler(store)(ctx, store)
	require.NoError(t, err)
	var stored wasmtypes.MsgStoreCodeResponse
	require.NoError(t, chain.AppCodec().Unmarshal(result.Data, &stored))

	instantiate := &wasmtypes.MsgInstantiateContract{
		Sender: sender.String(), CodeID: stored.CodeID, Label: "x-gov integration fixture", Msg: initMsg,
	}
	result, err = chain.MsgServiceRouter().Handler(instantiate)(ctx, instantiate)
	require.NoError(t, err)
	var instantiated wasmtypes.MsgInstantiateContractResponse
	require.NoError(t, chain.AppCodec().Unmarshal(result.Data, &instantiated))
	return sdk.MustAccAddressFromBech32(instantiated.Address)
}

func govFixtureExecute(chain *app.NibiruApp, ctx sdk.Context, sender, contract sdk.AccAddress, msg []byte) error {
	execute := &wasmtypes.MsgExecuteContract{Sender: sender.String(), Contract: contract.String(), Msg: msg}
	_, err := chain.MsgServiceRouter().Handler(execute)(ctx, execute)
	return err
}

func govRegisterHook(t *testing.T, chain *app.NibiruApp, ctx sdk.Context, sender, registry, target sdk.AccAddress, msg string) {
	t.Helper()
	require.NoError(t, govFixtureExecute(chain, ctx, sender, registry, govJSON(t, map[string]any{
		"config": map[string]any{"wasm_sudo_msg_calls": []wasmkeeper.WasmSudoMsgCall{
			{ContractAddr: target.String(), Msg: json.RawMessage(msg)},
		}},
	})))
	chain.SudoKeeper.WasmBlockHooksContract.Set(ctx, registry.String())
}

func govUpgradeMsg(name string, height int64) *upgradetypes.MsgSoftwareUpgrade {
	return &upgradetypes.MsgSoftwareUpgrade{
		Authority: authtypes.NewModuleAddress(govtypes.ModuleName).String(),
		Plan:      upgradetypes.Plan{Name: name, Height: height},
	}
}

type govProposalMessage struct {
	TypeURL string `json:"type_url"`
	Value   []byte `json:"value"`
}

type govProposalOutcome struct {
	ProposalID uint64 `json:"proposal_id"`
	YesCount   uint64 `json:"yes_count"`
	NoCount    uint64 `json:"no_count"`
	Status     string `json:"status"`
}

func TestGovFixtureUpgradeHandler(t *testing.T) {
	chain, ctx := newGovFixtureApp(t, nil)
	cached, _ := ctx.CacheContext()
	future := govUpgradeMsg("future", ctx.BlockHeight()+100)
	_, err := chain.MsgServiceRouter().Handler(future)(cached, future)
	require.NoError(t, err)
	plan, found := chain.UpgradeKeeper.GetUpgradePlan(cached)
	require.True(t, found)
	require.Equal(t, future.Plan, plan)

	past := govUpgradeMsg("past", ctx.BlockHeight()-1)
	require.NoError(t, past.ValidateBasic())
	_, err = chain.MsgServiceRouter().Handler(past)(cached, past)
	require.ErrorContains(t, err, "past")
	_, found = chain.UpgradeKeeper.GetUpgradePlan(ctx)
	require.False(t, found)
}

func TestGovFixtureEndBlockHook(t *testing.T) {
	chain, ctx := newGovFixtureApp(t, nil)
	sender := sdk.AccAddress(bytes.Repeat([]byte{1}, 20))
	registry := govFixtureInstantiate(t, chain, ctx, sender, wasmtestdata.WasmBlockHooksTesterContractWasm, []byte(`{}`))
	govRegisterHook(t, chain, ctx, sender, registry, registry, `{"increment":{"by":7}}`)

	ctx = ctx.WithGasMeter(sdk.NewGasMeter(govHookGasLimit))
	events := chain.EndBlocker(ctx, sdk.RequestEndBlock{Height: ctx.BlockHeight()}).Events
	govAssertHookResult(t, events, false)
	got, err := chain.WasmKeeper.QuerySmart(ctx, registry, []byte(`{"state":{}}`))
	require.NoError(t, err)
	var state struct {
		Count uint64 `json:"count"`
	}
	require.NoError(t, json.Unmarshal(got, &state))
	require.Equal(t, uint64(7), state.Count)
}

type govTestRouter func(sdk.Msg) baseapp.MsgServiceHandler

func (r govTestRouter) Handler(msg sdk.Msg) baseapp.MsgServiceHandler { return r(msg) }

type govReplyFailureEngine struct {
	wasmtypes.WasmEngine
	contract *sdk.AccAddress
	onReply  func(wvm.Reply)
}

func (e govReplyFailureEngine) Reply(
	checksum wasmvm.Checksum, env wvm.Env, reply wvm.Reply, store wasmvm.KVStore,
	api wasmvm.GoAPI, querier wasmvm.Querier, meter wasmvm.GasMeter, limit uint64, cost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	res, used, err := e.WasmEngine.Reply(checksum, env, reply, store, api, querier, meter, limit, cost)
	if err == nil && env.Contract.Address == e.contract.String() {
		e.onReply(reply)
		return nil, used, errGovTestReply
	}
	return res, used, err
}

func TestWasmGovScenarios(t *testing.T) {
	code := gov.ContractWasm()
	require.Equal(t, gov.ContractWasmSHA256, fmt.Sprintf("%x", sha256.Sum256(code)))
	for _, tc := range []struct {
		name       string
		status     string
		second     string
		childOOG   bool
		replyError bool
		calls      int
	}{
		{name: "schedule future plan", status: "executed", calls: 1},
		{name: "reject below yes threshold", status: "rejected"},
		{name: "rollback after past-height error", status: "failed", second: "past", calls: 2},
		{name: "child gas exhaustion", status: "failed", second: "future", childOOG: true, calls: 1},
		{name: "outer cache rollback after successful child", status: "open", replyError: true, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var contract sdk.AccAddress
			var handlerErrors []error
			var failedReply bool
			chain, ctx := newGovFixtureApp(t, func(chain *app.NibiruApp) []wasmkeeper.Option {
				router := govTestRouter(func(msg sdk.Msg) baseapp.MsgServiceHandler {
					handler := chain.MsgServiceRouter().Handler(msg)
					return func(ctx sdk.Context, msg sdk.Msg) (*sdk.Result, error) {
						require.Equal(t, uint64(govChildGasLimit), ctx.GasMeter().Limit())
						upgrade, ok := msg.(*upgradetypes.MsgSoftwareUpgrade)
						require.True(t, ok)
						require.Equal(t, authtypes.NewModuleAddress(govtypes.ModuleName).String(), upgrade.Authority)
						require.NotNil(t, handler)
						result, err := handler(ctx, msg)
						handlerErrors = append(handlerErrors, err)
						if err == nil {
							got, found := chain.UpgradeKeeper.GetUpgradePlan(ctx)
							require.True(t, found)
							require.Equal(t, upgrade.Plan, got)
						}
						if tc.childOOG {
							ctx.GasMeter().ConsumeGas(govChildGasLimit, "x-gov test child exhaustion after scheduling")
						}
						return result, err
					}
				})
				normal := wasmext.WasmMessageHandler(chain.WasmMsgHandlerArgs)
				messenger := wasmext.WrapGovExecution(normal, router, func(sdk.Context) sdk.AccAddress { return contract },
					func(ctx sdk.Context, address sdk.AccAddress, key []byte) []byte {
						return chain.WasmKeeper.QueryRaw(ctx, address, key)
					})
				options := []wasmkeeper.Option{
					wasmkeeper.WithQueryPlugins(&wasmkeeper.QueryPlugins{
						Stargate: wasmkeeper.AcceptListStargateQuerier(
							wasmext.WasmAcceptedStargateQueries(), chain.GRPCQueryRouter(), chain.AppCodec()),
					}),
					wasmkeeper.WithMessageHandler(messenger),
				}
				if tc.replyError {
					options = append(options, wasmkeeper.WithWasmEngineDecorator(func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
						return govReplyFailureEngine{engine, &contract, func(reply wvm.Reply) {
							require.Equal(t, uint64(1), reply.ID)
							require.NotNil(t, reply.Result.Ok)
							failedReply = true
						}}
					}))
				}
				return options
			})
			voters := []sdk.AccAddress{
				bytes.Repeat([]byte{1}, 20), bytes.Repeat([]byte{2}, 20), bytes.Repeat([]byte{3}, 20),
			}
			contract = govFixtureInstantiate(t, chain, ctx, voters[0], code, govJSON(t, map[string]any{"voters": []string{
				voters[0].String(), voters[1].String(), voters[2].String(),
			}}))
			registry := govFixtureInstantiate(t, chain, ctx, voters[0], wasmtestdata.WasmBlockHooksTesterContractWasm, []byte(`{}`))
			govRegisterHook(t, chain, ctx, voters[0], registry, contract, govFinalize)

			future := govUpgradeMsg("x-gov future", ctx.BlockHeight()+100)
			upgrades := []*upgradetypes.MsgSoftwareUpgrade{future}
			switch tc.second {
			case "past":
				upgrades = append(upgrades, govUpgradeMsg("x-gov past", ctx.BlockHeight()-1))
			case "future":
				upgrades = append(upgrades, govUpgradeMsg("x-gov second future", ctx.BlockHeight()+200))
			}
			var msgs []govProposalMessage
			for _, upgrade := range upgrades {
				require.NoError(t, upgrade.ValidateBasic())
				value, err := upgrade.Marshal()
				require.NoError(t, err)
				msgs = append(msgs, govProposalMessage{TypeURL: sdk.MsgTypeURL(upgrade), Value: value})
			}
			deadline := ctx.BlockTime().Add(time.Minute)
			require.NoError(t, govFixtureExecute(chain, ctx, voters[0], contract, govJSON(t, map[string]any{
				"propose": map[string]any{"deadline": deadline.Unix(), "msgs": msgs},
			})))
			open := govProposalOutcome{ProposalID: 1, Status: "open"}
			govAssertOutcome(t, chain, ctx, contract, open, false)
			yesVoters := 2
			if tc.status == "rejected" {
				yesVoters = 1
			}
			for i, voter := range voters {
				require.NoError(t, govFixtureExecute(chain, ctx, voter, contract, govJSON(t, map[string]any{
					"vote": map[string]any{"proposal_id": 1, "yes": i < yesVoters},
				})))
			}
			open.YesCount, open.NoCount = uint64(yesVoters), uint64(len(voters)-yesVoters)
			govAssertOutcome(t, chain, ctx, contract, open, false)

			ctx = ctx.WithBlockTime(deadline).WithGasMeter(sdk.NewGasMeter(govHookGasLimit))
			events := chain.EndBlocker(ctx, sdk.RequestEndBlock{Height: ctx.BlockHeight()}).Events
			require.Len(t, handlerErrors, tc.calls)
			if tc.calls > 0 {
				require.NoError(t, handlerErrors[0])
			}
			if tc.second == "past" {
				require.ErrorContains(t, handlerErrors[1], "past")
			}
			require.Equal(t, tc.replyError, failedReply)
			if tc.childOOG {
				require.GreaterOrEqual(t, ctx.GasMeter().GasConsumed(), uint64(govChildGasLimit))
			}
			govAssertHookResult(t, events, tc.replyError)

			plan, scheduled := chain.UpgradeKeeper.GetUpgradePlan(ctx)
			require.Equal(t, tc.status == "executed", scheduled)
			if scheduled {
				require.Equal(t, future.Plan, plan)
			}
			open.Status = tc.status
			govAssertOutcome(t, chain, ctx, contract, open, !tc.replyError)
		})
	}
}

func govAssertOutcome(t *testing.T, chain *app.NibiruApp, ctx sdk.Context, contract sdk.AccAddress, want govProposalOutcome, finalized bool) {
	t.Helper()
	smart, err := chain.WasmKeeper.QuerySmart(ctx, contract, []byte(govProposalQuery))
	require.NoError(t, err)
	require.JSONEq(t, string(govJSON(t, want)), string(smart))
	raw := chain.WasmKeeper.QueryRaw(ctx, contract, []byte(govFinalizedKey))
	if finalized {
		require.JSONEq(t, string(smart), string(raw))
	} else {
		require.Empty(t, raw)
	}
	require.Empty(t, chain.WasmKeeper.QueryRaw(ctx, contract, []byte(govPendingKey)))
}

func govAssertHookResult(t *testing.T, events []abci.Event, failed bool) {
	t.Helper()
	for _, event := range events {
		if event.Type != wasmtypes.EventTypeWasmBlockHookSummary {
			continue
		}
		attributes := make(map[string]string, len(event.Attributes))
		for _, attr := range event.Attributes {
			attributes[attr.Key] = attr.Value
		}
		require.Equal(t, "end_block", attributes[wasmtypes.AttributeKeyWasmBlockHook])
		require.Equal(t, "1", attributes[wasmtypes.AttributeKeyWasmBlockHookTotal])
		failures := attributes[wasmtypes.AttributeKeyWasmBlockHookFailures]
		if failed {
			require.Contains(t, failures, errGovTestReply.Error())
		} else {
			require.Empty(t, failures)
		}
		return
	}
	t.Fatal("registered end-block hook did not emit a summary")
}
