// Command contract_queries records what the Go node answers to the queries that
// contracts may send, with the error a contract sees and the gas it pays, for
// contract_query_test.rs. The modules have moved into their contracts.
//
// It needs a branch with those contracts (ud/rome-m4-stakingnet) and
// x/nutil/testapp/hashchain.go. From the repo root:
//
//	go run ./node/crates/nibiru-node/testdata/contract_queries > node/crates/nibiru-node/testdata/contract_queries.json
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"cosmossdk.io/math"
	"github.com/cosmos/gogoproto/proto"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	sdkioerrors "cosmossdk.io/errors"

	"github.com/NibiruChain/nibiru/v2/app/wasmext"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmstate"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	auth "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	distrkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	distr "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	gov "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	staking "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	tokenfactory "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const gasLimit = 3_000_000

type question struct {
	Request json.RawMessage `json:"request"`
	Answer  string          `json:"answer,omitempty"`
	// What a contract sees of a failure, or "panic".
	Error string `json:"error,omitempty"`
	Gas   uint64 `json:"gas"`
}

type block struct {
	Header  string            `json:"header"`
	State   map[string]string `json:"state"`
	Queries []question        `json:"queries"`
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func check(err error) { must(0, err) }

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func coin(n int64) sdk.Coin { return sdk.NewInt64Coin("unibi", n) }

func main() {
	c := must(testapp.NewHashChain(4))
	vals := fill(c)
	activate(c)
	aliases(c)
	c.Commit()
	out := record(c, vals)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	check(enc.Encode(out))
}

// activate moves the state of every module into its contract.
func activate(c *testapp.HashChain) {
	type activator interface{ ActivateContract(sdk.Context) error }
	for _, keeper := range []any{
		c.App.SudoKeeper, c.App.EpochsKeeper, c.App.InflationKeeper, c.App.TokenFactoryKeeper,
	} {
		check(keeper.(activator).ActivateContract(c.Ctx()))
	}
	check(any(c.App).(interface{ ActivateStakingFamily(sdk.Context) error }).ActivateStakingFamily(c.Ctx()))
}

// aliases writes a registry that has the first of two Wasm contracts.
func aliases(c *testapp.HashChain) {
	registry := bytes.Repeat([]byte{7}, 32)
	c.App.EvmKeeper.EvmState.WasmPlugins.Insert(c.Ctx(), evm.WasmPluginNameWasm20Registry, registry)
	records := prefix.NewStore(c.Ctx().KVStore(c.App.UnsafeFindStoreKey("wasm")), wasmtypes.GetContractStorePrefix(registry))
	records.Set(append([]byte{1}, wasmContract...), append(alias.Bytes(), 0, 0, 0, 0, 0, 0, 0, 1))
	records.Set(append([]byte{2}, alias.Bytes()...), wasmContract)
	check(c.App.BankKeeper.SendCoins(c.Ctx(), c.Addr(0), wasmContract, sdk.NewCoins(coin(55))))

	// And an Ethereum contract.
	code := []byte{0x60, 0x01, 0x60, 0x00}
	account := evmstate.NewEmptyAccount()
	account.Nonce, account.CodeHash = 1, crypto.Keccak256(code)
	account.BalanceNwei = uint256.NewInt(1_000_000_000_007)
	check(c.App.EvmKeeper.SetAccount(c.Ctx(), token, *account))
	c.App.EvmKeeper.SetCode(c.Ctx(), account.CodeHash, code)
	c.App.EvmKeeper.SetState(c.Ctx(), token, gethcommon.HexToHash("0x99"), []byte{5})
}

// fill writes records of every module that the queries read.
func fill(c *testapp.HashChain) (vals []sdk.ValAddress) {
	run := func(msg sdk.Msg) *sdk.Result {
		return must(c.App.MsgServiceRouter().Handler(msg)(c.Ctx(), msg))
	}
	vals = []sdk.ValAddress{sdk.ValAddress(c.Validator.PubKey().Address())}
	rates := staking.NewCommissionRates(
		math.LegacyMustNewDecFromStr("0.05"), math.LegacyMustNewDecFromStr("0.2"), math.LegacyMustNewDecFromStr("0.01"))
	// The last one has too few tokens to be bonded.
	for i, tokens := range []int64{3_000_000, 500_000} {
		val := sdk.ValAddress(c.Addr(1 + i))
		key := ed25519.GenPrivKeyFromSecret([]byte{byte(i)}).PubKey()
		run(must(staking.NewMsgCreateValidator(val, key, coin(tokens),
			staking.NewDescription("a validator", "", "", "", ""), rates, math.OneInt())))
		vals = append(vals, val)
	}
	c.Commit()

	a, b := c.Addr(0), c.Addr(1)
	for _, val := range vals {
		run(staking.NewMsgDelegate(a, val, coin(1_234_567)))
	}
	run(staking.NewMsgBeginRedelegate(b, vals[1], vals[0], coin(777_777)))
	run(staking.NewMsgUndelegate(a, vals[1], coin(1_111)))
	run(distr.NewMsgSetWithdrawAddress(a, c.Addr(3)))
	c.Commit()

	reward := func(n int64) {
		for i, val := range vals[:2] {
			coins := sdk.NewCoins(coin(n+int64(i)), sdk.NewInt64Coin("aaa", 3*n))
			check(c.App.BankKeeper.MintCoins(c.Ctx(), "inflation", coins))
			check(c.App.BankKeeper.SendCoinsFromModuleToModule(c.Ctx(), "inflation", "distribution", coins))
			c.App.DistrKeeper.AllocateTokensToValidator(c.Ctx(),
				c.App.StakingKeeper.Validator(c.Ctx(), val), sdk.NewDecCoinsFromCoins(coins...))
		}
	}
	reward(1_000_003)
	c.Commit()
	bonded := must2(c.App.StakingKeeper.GetValidator(c.Ctx(), vals[0]))
	c.App.StakingKeeper.Slash(c.Ctx(), must(bonded.GetConsAddr()), c.Ctx().BlockHeight(),
		bonded.GetConsensusPower(sdk.DefaultPowerReduction), math.LegacyMustNewDecFromStr("0.03"))
	c.Commit()
	reward(7_000_001)

	for _, denom := range []string{"unibi", "ibc/a", "aaa"} {
		c.App.BankKeeper.SetDenomMetaData(c.Ctx(), bank.Metadata{
			Description: "About <" + denom + ">", Base: denom, Display: "big" + denom, Name: "Näme", Symbol: "SYM",
			URI: "uri", URIHash: "hash",
			DenomUnits: []*bank.DenomUnit{{Denom: denom}, {Denom: "big" + denom, Exponent: 6, Aliases: []string{"x", "y"}}},
		})
	}
	c.App.SudoKeeper.Sudoers.Set(c.Ctx(), sudo.Sudoers{Root: a.String(), Roles: []sudo.RoleMembers{
		{Role: sudo.RoleChainParams, Members: []string{b.String()}},
		{Role: "tf_oper", Members: []string{b.String()}},
	}})
	for _, sub := range []string{"one", "two"} {
		run(&tokenfactory.MsgCreateDenom{Sender: a.String(), Subdenom: sub})
	}
	run(&tokenfactory.MsgCreateDenom{Sender: b.String(), Subdenom: "three"})
	run(&tokenfactory.MsgChangeAdmin{Sender: b.String(), Denom: factory(b, "three"), NewAdmin: a.String()})

	params := c.App.InflationKeeper.GetParams(c.Ctx())
	params.InflationEnabled, params.HasInflationStarted = true, true
	c.App.InflationKeeper.Params.Set(c.Ctx(), params)
	c.App.InflationKeeper.CurrentPeriod.Set(c.Ctx(), 7)
	c.App.InflationKeeper.NumSkippedEpochs.Set(c.Ctx(), 3)
	c.App.SudoKeeper.ZeroGasActors.Set(c.Ctx(), sudo.ZeroGasActors{
		Senders: []string{a.String()}, Contracts: []string{b.String()},
		AlwaysZeroGasContracts: []string{"0x000000000000000000000000000000000000dEaD"},
	})
	must(0, c.App.EvmKeeper.FunTokens.SafeInsert(c.Ctx(), token, "ibc/a", true))

	deposit := sdk.NewCoins(coin(1_000))
	send := bank.NewMsgSend(auth.NewModuleAddress("gov"), a, deposit)
	run(must(gov.NewMsgSubmitProposal([]sdk.Msg{send, send}, deposit, a.String(), "meta", "Title <1>", "a\nsummary")))
	run(must(gov.NewMsgSubmitProposal([]sdk.Msg{send}, deposit, b.String(), "", "Voting", "summary")))
	run(gov.NewMsgDeposit(a, 2, sdk.NewCoins(coin(20_000_000))))
	run(gov.NewMsgVoteWeighted(a, 2, gov.WeightedVoteOptions{
		gov.NewWeightedVoteOption(gov.OptionYes, math.LegacyMustNewDecFromStr("0.7")),
		gov.NewWeightedVoteOption(gov.OptionNo, math.LegacyMustNewDecFromStr("0.3")),
	}, "why"))
	run(gov.NewMsgVote(b, 2, gov.OptionAbstain, ""))
	c.Commit()
	return vals
}

var (
	wasmContract = bytes.Repeat([]byte{8}, 32)
	unregistered = bytes.Repeat([]byte{9}, 32)
	alias        = gethcommon.HexToAddress("0x00000000000000000000000000000000000000B2")
)

var token = gethcommon.HexToAddress("0x00000000000000000000000000000000000000A1")

func must2[T any](v T, found bool) T {
	if !found {
		panic("not found")
	}
	return v
}

func factory(creator sdk.AccAddress, sub string) string { return "tf/" + creator.String() + "/" + sub }

func dump(c *testapp.HashChain) map[string]string {
	out := map[string]string{}
	for _, name := range []string{
		"acc", "bank", "staking", "distribution", "gov", "sudo", "inflation", "epochs", "tokenfactory", "evm", "wasm",
	} {
		it := c.Ctx().KVStore(c.App.UnsafeFindStoreKey(name)).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			// The headers of past blocks are long, and no query here reads them.
			if name != "staking" || !bytes.HasPrefix(it.Key(), staking.HistoricalInfoKey) {
				out[name+"/"+b64(it.Key())] = b64(it.Value())
			}
		}
		check(it.Close())
	}
	return out
}

func record(c *testapp.HashChain, vals []sdk.ValAddress) block {
	header := c.Ctx().BlockHeader()
	out := block{Header: b64(must(header.Marshal())), State: dump(c)}
	plugins := wasmkeeper.DefaultQueryPlugins(
		c.App.BankKeeper, c.App.StakingKeeper, distrkeeper.NewQuerier(c.App.DistrKeeper), nil, &c.App.WasmKeeper,
	).Merge(&wasmkeeper.QueryPlugins{Stargate: wasmkeeper.AcceptListStargateQuerier(
		wasmext.WasmAcceptedStargateQueries(), c.App.GRPCQueryRouter(), c.App.AppCodec())})
	ask := func(req wvm.QueryRequest) {
		ctx, _ := c.Ctx().WithGasMeter(sdk.NewGasMeter(gasLimit)).CacheContext()
		q := question{Request: must(json.Marshal(req))}
		func() {
			defer func() {
				if r := recover(); r != nil {
					q.Error = "panic"
				}
			}()
			answer, err := plugins.HandleQuery(ctx, c.Addr(0), req)
			q.Answer = string(answer)
			if system := wvm.ToSystemError(err); err != nil && system != nil {
				q.Error = string(must(json.Marshal(system)))
			} else if err != nil {
				codespace, code, _ := sdkioerrors.ABCIInfo(err, false)
				q.Error = fmt.Sprintf("codespace: %s, code: %d", codespace, code)
			}
		}()
		q.Gas = ctx.GasMeter().GasConsumed()
		out.Queries = append(out.Queries, q)
	}
	a, b, nobody := c.Addr(0).String(), c.Addr(1).String(), sdk.AccAddress(make([]byte, 20)).String()
	people := []string{a, b, nobody, "", "nibi1nope", vals[0].String()}
	operators := []string{
		vals[0].String(), vals[1].String(), vals[2].String(), sdk.ValAddress(make([]byte, 20)).String(), "", "nibi1nope", a,
	}

	denoms := []string{"unibi", "aaa", factory(c.Addr(0), "one"), "nope", "", "!"}
	for _, denom := range denoms {
		ask(wvm.QueryRequest{Bank: &wvm.BankQuery{DenomMetadata: &wvm.DenomMetadataQuery{Denom: denom}}})
	}
	for _, page := range []*wvm.PageRequest{
		nil, {}, {Limit: 2}, {Limit: 2, Reverse: true}, {Key: []byte("ibc/a"), Limit: 1}, {Key: []byte("ibc/a"), Reverse: true},
		{Key: []byte("zzz"), Limit: 1}, {Key: []byte("zzz"), Reverse: true}, {Key: []byte("unibi"), Reverse: true},
	} {
		ask(wvm.QueryRequest{Bank: &wvm.BankQuery{AllDenomMetadata: &wvm.AllDenomMetadataQuery{Pagination: page}}})
	}

	stake := func(q wvm.StakingQuery) { ask(wvm.QueryRequest{Staking: &q}) }
	stake(wvm.StakingQuery{BondedDenom: &struct{}{}})
	stake(wvm.StakingQuery{AllValidators: &wvm.AllValidatorsQuery{}})
	reward := func(q wvm.DistributionQuery) { ask(wvm.QueryRequest{Distribution: &q}) }
	for _, val := range operators {
		stake(wvm.StakingQuery{Validator: &wvm.ValidatorQuery{Address: val}})
	}
	for _, person := range people {
		stake(wvm.StakingQuery{AllDelegations: &wvm.AllDelegationsQuery{Delegator: person}})
		reward(wvm.DistributionQuery{DelegatorWithdrawAddress: &wvm.DelegatorWithdrawAddressQuery{DelegatorAddress: person}})
		reward(wvm.DistributionQuery{DelegationTotalRewards: &wvm.DelegationTotalRewardsQuery{DelegatorAddress: person}})
		reward(wvm.DistributionQuery{DelegatorValidators: &wvm.DelegatorValidatorsQuery{DelegatorAddress: person}})
		for _, val := range operators {
			stake(wvm.StakingQuery{Delegation: &wvm.DelegationQuery{Delegator: person, Validator: val}})
			reward(wvm.DistributionQuery{DelegationRewards: &wvm.DelegationRewardsQuery{DelegatorAddress: person, ValidatorAddress: val}})
		}
	}

	asked := map[string]bool{}
	grpc := func(path string, requests ...proto.Message) {
		asked[path] = true
		for _, request := range requests {
			ask(wvm.QueryRequest{Stargate: &wvm.StargateQuery{Path: path, Data: must(proto.Marshal(request))}})
		}
	}
	grpc("/cosmos.auth.v1beta1.Query/Params", &auth.QueryParamsRequest{})
	grpc("/cosmos.auth.v1beta1.Query/Account", &auth.QueryAccountRequest{Address: a})
	const q = "/cosmos.bank.v1beta1.Query/"
	grpc(q+"Params", &bank.QueryParamsRequest{})
	grpc(q+"Balance", &bank.QueryBalanceRequest{Address: a, Denom: "unibi"})
	grpc(q+"SupplyOf", &bank.QuerySupplyOfRequest{Denom: "unibi"})
	grpc(q+"AllBalances", &bank.QueryAllBalancesRequest{Address: a, Pagination: &query.PageRequest{Limit: 1}})
	for _, denom := range denoms {
		grpc(q+"DenomMetadata", &bank.QueryDenomMetadataRequest{Denom: denom})
		grpc("/nibiru.tokenfactory.v1.Query/DenomInfo", &tokenfactory.QueryDenomInfoRequest{Denom: denom})
	}
	for _, denom := range []string{"tf/a", "tf//b", "tf/a/", "x/a/b", factory(c.Addr(0), "none"), factory(c.Addr(1), "three")} {
		grpc("/nibiru.tokenfactory.v1.Query/DenomInfo", &tokenfactory.QueryDenomInfoRequest{Denom: denom})
	}
	grpc("/nibiru.tokenfactory.v1.Query/Params", &tokenfactory.QueryParamsRequest{})
	for _, person := range people {
		grpc("/nibiru.tokenfactory.v1.Query/Denoms", &tokenfactory.QueryDenomsRequest{Creator: person})
	}

	const g = "/cosmos.gov.v1.Query/"
	for _, id := range []uint64{0, 1, 2, 3} {
		grpc(g+"Proposal", &gov.QueryProposalRequest{ProposalId: id})
		for _, person := range people {
			grpc(g+"Vote", &gov.QueryVoteRequest{ProposalId: id, Voter: person})
		}
	}
	for _, kind := range []string{"deposit", "voting", "tallying", "", "nope"} {
		grpc(g+"Params", &gov.QueryParamsRequest{ParamsType: kind})
	}

	grpc("/nibiru.epochs.v1.Query/EpochInfos", &epochs.QueryEpochInfosRequest{})
	for _, name := range []string{"30 min", "day", "nope", ""} {
		grpc("/nibiru.epochs.v1.Query/CurrentEpoch", &epochs.QueryCurrentEpochRequest{Identifier: name})
	}
	const m = "/nibiru.inflation.v1.Query/"
	grpc(m+"Period", &mint.QueryPeriodRequest{})
	grpc(m+"EpochMintProvision", &mint.QueryEpochMintProvisionRequest{})
	grpc(m+"SkippedEpochs", &mint.QuerySkippedEpochsRequest{})
	grpc(m+"CirculatingSupply", &mint.QueryCirculatingSupplyRequest{})
	grpc(m+"InflationRate", &mint.QueryInflationRateRequest{})
	grpc(m+"Params", &mint.QueryParamsRequest{})
	grpc("/nibiru.sudo.v1.Query/QuerySudoers", &sudo.QuerySudoersRequest{})
	grpc("/nibiru.sudo.v1.Query/QueryZeroGasActors", &sudo.QueryZeroGasActorsRequest{})

	const e = "/eth.evm.v1.Query/"
	wnibi := c.App.EvmKeeper.GetParams(c.Ctx()).CanonicalWnibi.Hex()
	hexA := eth.NibiruAddrToEthAddr(c.Addr(0)).Hex()
	for _, address := range []string{
		a, hexA, wnibi, nobody, "", "0x12", "nibi1nope", alias.Hex(), token.Hex(), vals[0].String(),
		sdk.AccAddress(wasmContract).String(), sdk.AccAddress(unregistered).String(), sdk.AccAddress{1, 2}.String(),
	} {
		grpc(e+"EthAccount", &evm.QueryEthAccountRequest{Address: address})
		grpc(e+"Balance", &evm.QueryBalanceRequest{Address: address})
		grpc(e+"Code", &evm.QueryCodeRequest{Address: address})
		grpc(e+"Storage", &evm.QueryStorageRequest{Address: address, Key: "0x0"}, &evm.QueryStorageRequest{Address: address, Key: "0x99"})
	}
	for _, address := range []string{
		sdk.ConsAddress(c.Validator.PubKey().Address()).String(), sdk.ConsAddress(make([]byte, 20)).String(), "", a,
	} {
		grpc(e+"ValidatorAccount", &evm.QueryValidatorAccountRequest{ConsAddress: address})
	}
	grpc(e+"Params", &evm.QueryParamsRequest{})
	grpc(e+"BaseFee", &evm.QueryBaseFeeRequest{})
	for _, name := range []string{"ibc/a", token.Hex(), "unibi", "", "a\x00b"} {
		grpc(e+"FunTokenMapping", &evm.QueryFunTokenMappingRequest{Token: name})
	}
	// name(), a transfer between accounts, a call that reverts, and bad ones.
	for _, args := range []string{
		fmt.Sprintf(`{"to":%q,"data":"0x06fdde03"}`, wnibi), fmt.Sprintf(`{"from":%q,"to":%q,"value":"0x1"}`, hexA, token.Hex()),
		fmt.Sprintf(`{"to":%q,"data":"0xa9059cbb"}`, wnibi), `{`, ``,
	} {
		for _, limit := range []uint64{1_000_000, 0} {
			request := &evm.EthCallRequest{Args: []byte(args), GasCap: limit}
			grpc(e+"EthCall", request)
			grpc(e+"EstimateGas", request)
		}
	}

	var left []string
	for path := range wasmext.WasmAcceptedStargateQueries() {
		if !asked[path] {
			left = append(left, path)
		}
	}
	sort.Strings(left)
	fmt.Fprintln(os.Stderr, "accepted and not asked:", left)
	return out
}
