package slashing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sdkmath "cosmossdk.io/math"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
)

var (
	contractAddr = sdk.AccAddress(bytes.Repeat([]byte{9}, 32))
	one          = bytes.Repeat([]byte{1}, 20)
	blockTime    = time.Unix(1_790_000_000, 5).UTC()
)

func init() {
	config := sdk.GetConfig()
	config.SetBech32PrefixForAccount("nibi", "nibipub")
	config.SetBech32PrefixForValidator("nibivaloper", "nibivaloperpub")
	config.SetBech32PrefixForConsensusNode("nibivalcons", "nibivalconspub")
}

// host is the format both sides agree on. The Rust tests read the same file.
type host struct {
	Sudo         []json.RawMessage `json:"sudo"`
	Execute      []json.RawMessage `json:"execute"`
	SigningInfos json.RawMessage   `json:"signing_infos"`
	AllEvidence  json.RawMessage   `json:"all_evidence"`
}

func readHost(t *testing.T) (h host) {
	data, err := os.ReadFile("../../wasm-contracts/x-slashing/testdata/host.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &h))
	return h
}

// vm stands in for the Wasm VM. It records messages and answers queries.
type vm struct {
	inactive bool
	sent     []string
	sender   sdk.AccAddress
	answers  map[string]json.RawMessage
	events   sdk.Events
	err      error
}

func (v *vm) XContract(ctx sdk.Context, _ string) (sdk.AccAddress, bool) {
	ctx.GasMeter().ConsumeGas(1_000, "role lookup")
	return contractAddr, !v.inactive
}

func (v *vm) Sudo(ctx sdk.Context, _ sdk.AccAddress, msg []byte) ([]byte, error) {
	v.sent = append(v.sent, string(msg))
	ctx.EventManager().EmitEvents(v.events)
	return nil, v.err
}

func (v *vm) Execute(ctx sdk.Context, contract, sender sdk.AccAddress, msg []byte, _ sdk.Coins) ([]byte, error) {
	v.sender = sender
	return v.Sudo(ctx, contract, msg)
}

func (v *vm) QuerySmart(_ sdk.Context, _ sdk.AccAddress, req []byte) ([]byte, error) {
	var name map[string]json.RawMessage
	if err := json.Unmarshal(req, &name); err != nil {
		return nil, err
	}
	for key := range name {
		if answer, ok := v.answers[key]; ok {
			return answer, nil
		}
	}
	return nil, fmt.Errorf("no answer for %s", req)
}

func newContext() sdk.Context {
	return sdk.NewContext(nil, tmproto.Header{Height: 100, Time: blockTime}, false, log.NewNopLogger()).
		WithGasMeter(sdk.NewGasMeter(1_000_000)).
		WithConsensusParams(&tmproto.ConsensusParams{Evidence: &tmproto.EvidenceParams{
			MaxAgeNumBlocks: 15, MaxAgeDuration: 30 * time.Second,
		}})
}

func TestSudoMessages(t *testing.T) {
	want, v, ctx := readHost(t), &vm{}, newContext()
	contract := NewContract(v, v)
	validator := func(id byte, power int64) abci.Validator {
		return abci.Validator{Address: bytes.Repeat([]byte{id}, 20), Power: power}
	}
	contract.BeginBlock(ctx, sdk.RequestBeginBlock{
		LastCommitInfo: abci.CommitInfo{Votes: []abci.VoteInfo{
			{Validator: validator(1, 10), BlockIdFlag: tmproto.BlockIDFlagCommit},
			{Validator: validator(2, 20), BlockIdFlag: tmproto.BlockIDFlagNil},
			{Validator: validator(3, 30), BlockIdFlag: tmproto.BlockIDFlagAbsent},
		}},
		ByzantineValidators: []abci.Misbehavior{
			{Type: abci.MisbehaviorType_UNKNOWN, Validator: validator(2, 20)},
			{Type: abci.MisbehaviorType_DUPLICATE_VOTE, Validator: validator(1, 10), Height: 99, Time: blockTime},
		},
	})
	require.NoError(t, contract.AfterValidatorBonded(ctx, one, one))
	require.NoError(t, contract.Settle(ctx))
	require.Len(t, v.sent, len(want.Sudo))
	for i := range want.Sudo {
		require.JSONEq(t, string(want.Sudo[i]), v.sent[i])
	}

	v.err = fmt.Errorf("broken")
	require.Panics(t, func() { contract.BeginBlock(ctx, sdk.RequestBeginBlock{}) })
}

func mainnetParams() slashingtypes.Params {
	return slashingtypes.NewParams(35_000, sdkmath.LegacyNewDecWithPrec(5, 1), 600*time.Second,
		sdkmath.LegacyNewDecWithPrec(5, 2), sdkmath.LegacyNewDecWithPrec(1, 4))
}

func TestTransactions(t *testing.T) {
	want, v, ctx := readHost(t), &vm{}, newContext()
	gov := sdk.AccAddress(bytes.Repeat([]byte{4}, 20))
	server := NewServer(NewContract(v, v), gov.String(), nil, nil)

	_, err := server.Unjail(sdk.WrapSDKContext(ctx), &slashingtypes.MsgUnjail{ValidatorAddr: sdk.ValAddress(one).String()})
	require.NoError(t, err)
	require.Equal(t, sdk.AccAddress(one), v.sender)
	require.JSONEq(t, string(want.Execute[0]), v.sent[0])

	update := &slashingtypes.MsgUpdateParams{Authority: gov.String(), Params: mainnetParams()}
	_, err = server.UpdateParams(sdk.WrapSDKContext(ctx), update)
	require.NoError(t, err)
	require.Equal(t, gov, v.sender)
	// Compare as params, because Go writes 0.5 with 18 digits.
	var got, expected struct {
		UpdateParams struct {
			Params contractParams `json:"params"`
		} `json:"update_params"`
	}
	require.NoError(t, json.Unmarshal([]byte(v.sent[1]), &got))
	require.NoError(t, json.Unmarshal(want.Execute[1], &expected))
	require.Equal(t, expected, got)

	update.Authority = sdk.AccAddress(one).String()
	_, err = server.UpdateParams(sdk.WrapSDKContext(ctx), update)
	require.ErrorIs(t, err, govtypes.ErrInvalidSigner)
	require.Len(t, v.sent, 2)

	for _, sentinel := range sentinels {
		v.err = fmt.Errorf("execute wasm contract failed: %s", sentinel)
		_, err = server.Unjail(sdk.WrapSDKContext(ctx), &slashingtypes.MsgUnjail{ValidatorAddr: sdk.ValAddress(one).String()})
		require.ErrorIs(t, err, sentinel)
	}
}

func TestQueries(t *testing.T) {
	want, ctx := readHost(t), sdk.WrapSDKContext(newContext())
	var update struct {
		UpdateParams struct {
			Params json.RawMessage `json:"params"`
		} `json:"update_params"`
	}
	require.NoError(t, json.Unmarshal(want.Execute[1], &update))
	var infos, items []json.RawMessage
	require.NoError(t, json.Unmarshal(want.SigningInfos, &infos))
	require.NoError(t, json.Unmarshal(want.AllEvidence, &items))
	var item struct {
		Evidence json.RawMessage `json:"evidence"`
	}
	require.NoError(t, json.Unmarshal(items[0], &item))
	v := &vm{answers: map[string]json.RawMessage{
		"params": update.UpdateParams.Params, "signing_info": infos[0],
		"signing_infos": want.SigningInfos, "evidence": item.Evidence, "all_evidence": want.AllEvidence,
	}}
	server := NewServer(NewContract(v, v), "", nil, nil)
	evidence := NewEvidenceServer(NewContract(v, v), nil)

	params, err := server.Params(ctx, &slashingtypes.QueryParamsRequest{})
	require.NoError(t, err)
	require.Equal(t, mainnetParams(), params.Params)

	info := slashingtypes.ValidatorSigningInfo{
		Address: sdk.ConsAddress(one).String(), StartHeight: 7, IndexOffset: 12,
		JailedUntil: evidencetypes.DoubleSignJailEndTime.UTC(), Tombstoned: true, MissedBlocksCounter: 3,
	}
	single, err := server.SigningInfo(ctx, &slashingtypes.QuerySigningInfoRequest{ConsAddress: info.Address})
	require.NoError(t, err)
	require.Equal(t, info, single.ValSigningInfo)
	all, err := server.SigningInfos(ctx, &slashingtypes.QuerySigningInfosRequest{})
	require.NoError(t, err)
	require.Equal(t, []slashingtypes.ValidatorSigningInfo{info}, all.Info)
	require.Equal(t, uint64(1), all.Pagination.Total)

	record := &evidencetypes.Equivocation{Height: 99, Time: blockTime, Power: 10, ConsensusAddress: info.Address}
	encoded, err := record.Marshal()
	require.NoError(t, err)
	found, err := evidence.Evidence(ctx, &evidencetypes.QueryEvidenceRequest{Hash: "00ff"})
	require.NoError(t, err)
	require.Equal(t, encoded, found.Evidence.Value)
	list, err := evidence.AllEvidence(ctx, &evidencetypes.QueryAllEvidenceRequest{})
	require.NoError(t, err)
	require.Len(t, list.Evidence, 1)
	require.Equal(t, encoded, list.Evidence[0].Value)

	v.answers["missed_slots"] = json.RawMessage(`["2","5","300"]`)
	exported, err := server.ExportGenesis(sdk.UnwrapSDKContext(ctx))
	require.NoError(t, err)
	require.Equal(t, slashingtypes.NewGenesisState(mainnetParams(),
		[]slashingtypes.SigningInfo{{Address: info.Address, ValidatorSigningInfo: info}},
		[]slashingtypes.ValidatorMissedBlocks{{Address: info.Address, MissedBlocks: []slashingtypes.MissedBlock{
			{Index: 2, Missed: true}, {Index: 5, Missed: true}, {Index: 300, Missed: true},
		}}}), exported)
	exportedEvidence, err := evidence.ExportGenesis(sdk.UnwrapSDKContext(ctx))
	require.NoError(t, err)
	require.Equal(t, list.Evidence, exportedEvidence.Evidence)

	v.answers["evidence"] = json.RawMessage("null")
	_, err = evidence.Evidence(ctx, &evidencetypes.QueryEvidenceRequest{Hash: "00ff"})
	require.ErrorContains(t, err, "not found")
}

func TestPagesFollowNativeKeys(t *testing.T) {
	records := []int{3, 1, 2}
	page := func(req *query.PageRequest) ([]int, *query.PageResponse) {
		out, res, err := paginate(records, req,
			func(i int) ([]byte, error) { return []byte{byte(i)}, nil },
			func(i int) (int, error) { return i, nil })
		require.NoError(t, err)
		return out, res
	}
	first, res := page(&query.PageRequest{Limit: 2, CountTotal: true})
	require.Equal(t, []int{1, 2}, first)
	require.Equal(t, []byte{3}, res.NextKey)
	require.Equal(t, uint64(3), res.Total)
	rest, res := page(&query.PageRequest{Key: res.NextKey, Limit: 2})
	require.Equal(t, []int{3}, rest)
	require.Nil(t, res.NextKey)
}

func TestNativeEvents(t *testing.T) {
	event := func(name, emitter string) sdk.Event {
		return sdk.NewEvent(name,
			sdk.NewAttribute("_contract_address", emitter), sdk.NewAttribute("power", "10"))
	}
	other := event("wasm-slash", "someone else")
	v, ctx := &vm{events: sdk.Events{
		event("wasm-slash", contractAddr.String()), other, sdk.NewEvent("burn"),
	}}, newContext()
	NewContract(v, v).BeginBlock(ctx, sdk.RequestBeginBlock{})
	require.Equal(t, sdk.Events{
		sdk.NewEvent("slash", sdk.NewAttribute("power", "10")), other, sdk.NewEvent("burn"),
	}, ctx.EventManager().Events())
}

// native marks the calls that reach the native module.
type native struct {
	slashingtypes.MsgServer
	slashingtypes.QueryServer
	calls int
}

func (n *native) Unjail(context.Context, *slashingtypes.MsgUnjail) (*slashingtypes.MsgUnjailResponse, error) {
	n.calls++
	return &slashingtypes.MsgUnjailResponse{}, nil
}

func TestInactiveContractUsesNativeModuleAndNoGas(t *testing.T) {
	v, n, ctx := &vm{inactive: true}, &native{}, newContext()
	server := NewServer(NewContract(v, v), "", n, n)
	_, err := server.Unjail(sdk.WrapSDKContext(ctx), &slashingtypes.MsgUnjail{})
	require.NoError(t, err)
	require.Equal(t, 1, n.calls)
	require.Empty(t, v.sent)
	require.Zero(t, ctx.GasMeter().GasConsumed())
}
