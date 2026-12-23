// Command queries records what the Go node answers about modules that live in
// contracts, together with the state that it reads, for queries_test.rs.
//
// It needs the home of a stopped node with staking and gov as contracts, on a
// branch that has them (ud/rome-m4-stakingnet), and changes that home: it adds
// a block with delegations, redelegations and proposals. Work on a copy.
//
//	go run -tags pebbledb ./node/crates/nibiru-node/testdata/queries HOME HEIGHT... > queries.json
//
// HEIGHTs are older blocks to record as well.
package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cosmos/gogoproto/proto"

	sdkmath "cosmossdk.io/math"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	gov "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	staking "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const chainID = "nibiru-stakingnet-0"

type answer struct {
	Path string `json:"path"`
	// The request as text, for people.
	About string `json:"about"`
	Data  string `json:"data"`
	Value string `json:"value,omitempty"`
	// Instead of a long value, its hash.
	Sha256    string `json:"sha256,omitempty"`
	Codespace string `json:"codespace,omitempty"`
	Code      uint32 `json:"code,omitempty"`
	Log       string `json:"log,omitempty"`
}

type block struct {
	Height  int64             `json:"height"`
	State   map[string]string `json:"state"`
	Answers []answer          `json:"answers"`
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

type options string

func (home options) Get(name string) any {
	if name == flags.FlagHome {
		return string(home)
	}
	return nil
}

func main() {
	home := os.Args[1]
	db := must(dbm.NewDB("application", dbm.PebbleDBBackend, filepath.Join(home, "data")))
	node := app.NewNibiruApp(log.NewNopLogger(), db, nil, true, options(home), baseapp.SetChainID(chainID))
	var out []block
	for _, height := range os.Args[2:] {
		out = append(out, record(node, must(strconv.ParseInt(height, 10, 64))))
	}
	extend(node)
	out = append(out, record(node, node.LastBlockHeight()))
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	if err := enc.Encode(out); err != nil {
		panic(err)
	}
}

func account(i int) sdk.AccAddress {
	return authtypes.NewModuleAddress(fmt.Sprintf("queries-%d", i))
}

func validators(ctx sdk.Context, node *app.NibiruApp) (all []sdk.ValAddress) {
	for _, v := range node.StakingKeeper.GetAllValidators(ctx) {
		all = append(all, v.GetOperator())
	}
	return all
}

// extend runs messages in a block of its own.
func extend(node *app.NibiruApp) {
	header := tmproto.Header{
		ChainID: chainID, Height: node.LastBlockHeight() + 1,
		Time: time.Date(2027, 1, 2, 3, 4, 5, 678, time.UTC),
	}
	node.BeginBlock(sdk.RequestBeginBlock{Header: header})
	ctx := node.NewContext(false, header)
	run := func(msg sdk.Msg) *sdk.Result {
		return must(node.MsgServiceRouter().Handler(msg)(ctx, msg))
	}
	coin := func(n int64) sdk.Coin { return sdk.NewInt64Coin("unibi", n) }
	vals := validators(ctx, node)

	for i := range 20 {
		run(bank.NewMsgSend(sdk.AccAddress(vals[i%len(vals)]), account(i), sdk.NewCoins(coin(50_000_000))))
		for j, val := range vals {
			run(staking.NewMsgDelegate(account(i), val, coin(int64(1_000_003+7_919*i+104_729*j))))
		}
	}
	for i := range 3 {
		run(staking.NewMsgUndelegate(account(i), vals[i], coin(333_331)))
		run(staking.NewMsgUndelegate(account(i), vals[i], coin(1)))
		run(staking.NewMsgUndelegate(account(i), vals[3], coin(77)))
		run(staking.NewMsgBeginRedelegate(account(i), vals[0], vals[1+i], coin(100_003)))
		run(staking.NewMsgBeginRedelegate(account(i), vals[0], vals[1+i], coin(17)))
	}
	params := node.InflationKeeper.GetParams(ctx)
	params.InflationEnabled = true
	params.HasInflationStarted = true
	params.PolynomialFactors[0] = sdkmath.LegacyMustNewDecFromStr("-0.000000000000000017")
	params.PolynomialFactors[1] = sdkmath.LegacyMustNewDecFromStr("12.5")
	node.InflationKeeper.Params.Set(ctx, params)
	node.InflationKeeper.CurrentPeriod.Set(ctx, 7)
	if err := node.InflationKeeper.ActivateContract(ctx); err != nil {
		panic(err)
	}
	node.SudoKeeper.ZeroGasActors.Set(ctx, sudo.ZeroGasActors{
		Senders: []string{account(1).String()}, Contracts: []string{account(2).String()},
		AlwaysZeroGasContracts: []string{"0x000000000000000000000000000000000000dEaD"},
	})

	for _, denom := range []string{"unibi", "tf/a/b", "aaa"} {
		node.BankKeeper.SetDenomMetaData(ctx, bank.Metadata{
			Description: "About " + denom, Base: denom, Display: "big" + denom, Name: "Name", Symbol: "SYM",
			DenomUnits: []*bank.DenomUnit{{Denom: denom}, {Denom: "big" + denom, Exponent: 6, Aliases: []string{"x", "y"}}},
		})
	}

	deposit := func(n int64) sdk.Coins { return sdk.NewCoins(coin(n)) }
	send := func(memo int) sdk.Msg {
		return bank.NewMsgSend(authtypes.NewModuleAddress("gov"), account(memo), deposit(1))
	}
	// More than one record of 100 KiB.
	var many []sdk.Msg
	for i := range 900 {
		many = append(many, send(i))
	}
	var last gov.MsgSubmitProposalResponse
	for i, msgs := range [][]sdk.Msg{{send(1), send(2)}, many, {}} {
		title := fmt.Sprintf("Title <%d> & \"ünicode\"", i)
		metadata := fmt.Sprintf("metadata %d", i)
		res := run(must(gov.NewMsgSubmitProposal(msgs, deposit(1_000), account(i).String(), metadata, title, "a\nsummary")))
		if err := last.Unmarshal(res.MsgResponses[0].Value); err != nil {
			panic(err)
		}
	}
	run(gov.NewMsgDeposit(account(3), last.ProposalId, deposit(20_000_000)))
	run(gov.NewMsgVote(account(3), last.ProposalId, gov.OptionYes, ""))
	node.EndBlock(sdk.RequestEndBlock{Height: header.Height})
	node.Commit()
}

// record writes the state that the queries may read, and their answers.
func record(node *app.NibiruApp, height int64) block {
	cache := must(node.CommitMultiStore().CacheMultiStoreWithVersion(height))
	out := block{Height: height, State: map[string]string{}}
	dump := func(name string, prefix []byte) {
		it := storetypes.KVStorePrefixIterator(cache.GetKVStore(node.UnsafeFindStoreKey(name)), prefix)
		defer it.Close()
		for ; it.Valid(); it.Next() {
			// The headers of past blocks are long, and no query here reads them.
			if name != "staking" || it.Key()[0] != staking.HistoricalInfoKey[0] {
				out.State[name+"/"+b64(it.Key())] = b64(it.Value())
			}
		}
	}
	for _, name := range []string{"staking", "sudo", "inflation"} {
		dump(name, nil)
	}
	for _, pool := range []string{staking.BondedPoolName, staking.NotBondedPoolName} {
		dump("bank", bank.CreateAccountBalancesPrefix(authtypes.NewModuleAddress(pool)))
	}
	dump("bank", bank.DenomMetadataPrefix)
	for _, role := range []string{"x/staking", "x/gov", "x/mint", "x/sudo"} {
		key := append([]byte{0x11}, role...)
		dump("wasm", key)
		dump("wasm", []byte{0x01})
		if contract := cache.GetKVStore(node.UnsafeFindStoreKey("wasm")).Get(key); contract != nil {
			dump("wasm", append([]byte{0x02}, contract...))
			dump("wasm", append([]byte{0x03}, contract...))
		}
	}

	ask := func(path string, request proto.Message) abci.ResponseQuery {
		data := must(proto.Marshal(request))
		res := node.Query(abci.RequestQuery{Path: path, Data: data, Height: height})
		a := answer{
			Path: path, About: strings.TrimSpace(proto.CompactTextString(request)), Data: b64(data),
			Codespace: res.Codespace, Code: res.Code, Log: res.Log, Value: b64(res.Value),
		}
		if len(res.Value) > 2048 {
			a.Value, a.Sha256 = "", fmt.Sprintf("%x", sha256.Sum256(res.Value))
		}
		out.Answers = append(out.Answers, a)
		return res
	}
	// Every shape of a page, and the page after the first one.
	pages := func(path string, with func(*query.PageRequest) proto.Message, next func([]byte) *query.PageResponse) {
		first := ask(path, with(&query.PageRequest{Limit: 1}))
		for _, page := range []*query.PageRequest{
			nil, {}, {Limit: 2, CountTotal: true}, {Offset: 1, Limit: 2}, {Offset: 1, Limit: 1, CountTotal: true},
			{Offset: 1000}, {Limit: 2, Reverse: true}, {Offset: 1, Limit: 1, Reverse: true},
			{Limit: 1<<64 - 1}, {Limit: 1<<64 - 1, CountTotal: true}, {Offset: 1, Key: []byte{1}}, {Offset: 1, Key: []byte{}},
			{Key: []byte{0}}, {Key: []byte{0xFF, 0xFF}}, {Key: []byte{0}, Reverse: true}, {Key: []byte{0xFF, 0xFF}, Reverse: true},
		} {
			ask(path, with(page))
		}
		if first.Code != 0 {
			return
		}
		if key := next(first.Value).NextKey; len(key) > 0 {
			for _, page := range []*query.PageRequest{
				{Key: key}, {Key: key, Limit: 1}, {Key: key, Limit: 2, CountTotal: true},
				{Key: key, Reverse: true}, {Key: key, Limit: 1, Reverse: true},
			} {
				ask(path, with(page))
			}
		}
	}

	ask("/nibiru.sudo.v1.Query/QueryZeroGasActors", &sudo.QueryZeroGasActorsRequest{})
	ask("/nibiru.inflation.v1.Query/Params", &mint.QueryParamsRequest{})
	ask("/nibiru.inflation.v1.Query/Period", &mint.QueryPeriodRequest{})

	const w = "/cosmwasm.wasm.v1.Query/"
	pages(w+"Codes", func(p *query.PageRequest) proto.Message {
		return &wasm.QueryCodesRequest{Pagination: p}
	}, func(bz []byte) *query.PageResponse {
		var r wasm.QueryCodesResponse
		must(0, r.Unmarshal(bz))
		return r.Pagination
	})
	if contract := cache.GetKVStore(node.UnsafeFindStoreKey("wasm")).Get([]byte("\x11x/staking")); contract != nil {
		pages(w+"AllContractState", func(p *query.PageRequest) proto.Message {
			return &wasm.QueryAllContractStateRequest{Address: sdk.AccAddress(contract).String(), Pagination: p}
		}, func(bz []byte) *query.PageResponse {
			var r wasm.QueryAllContractStateResponse
			must(0, r.Unmarshal(bz))
			return r.Pagination
		})
	}
	for _, address := range []string{"nibi1nope", "", account(9).String()} {
		ask(w+"AllContractState", &wasm.QueryAllContractStateRequest{Address: address})
	}
	pages("/cosmos.bank.v1beta1.Query/DenomsMetadata", func(p *query.PageRequest) proto.Message {
		return &bank.QueryDenomsMetadataRequest{Pagination: p}
	}, func(bz []byte) *query.PageResponse {
		var r bank.QueryDenomsMetadataResponse
		must(0, r.Unmarshal(bz))
		return r.Pagination
	})

	const q = "/cosmos.staking.v1beta1.Query/"
	ask(q+"Pool", &staking.QueryPoolRequest{})
	for _, status := range []string{"BOND_STATUS_UNBONDING", "BOND_STATUS_UNBONDED", "BOND_STATUS_UNSPECIFIED", "bonded"} {
		ask(q+"Validators", &staking.QueryValidatorsRequest{Status: status})
	}
	for _, status := range []string{"", "BOND_STATUS_BONDED"} {
		pages(q+"Validators", func(p *query.PageRequest) proto.Message {
			return &staking.QueryValidatorsRequest{Status: status, Pagination: p}
		}, func(bz []byte) *query.PageResponse {
			var r staking.QueryValidatorsResponse
			must(0, r.Unmarshal(bz))
			return r.Pagination
		})
	}
	var all staking.QueryValidatorsResponse
	must(0, all.Unmarshal(node.Query(abci.RequestQuery{Path: q + "Validators", Height: height}).Value))
	var operators []string
	for _, v := range all.Validators {
		operators = append(operators, v.OperatorAddress)
	}
	unknownValidator := sdk.ValAddress(account(9)).String()
	delegators := []string{account(0).String(), account(1).String(), account(9).String()}
	for _, operator := range operators {
		delegators = append(delegators, sdk.AccAddress(must(sdk.ValAddressFromBech32(operator))).String())
	}
	bad := []string{"", "nibi1nope", operators[0], delegators[0], " "}

	for i, address := range append(append([]string{unknownValidator}, bad...), operators...) {
		delegations := func(p *query.PageRequest) proto.Message {
			return &staking.QueryValidatorDelegationsRequest{ValidatorAddr: address, Pagination: p}
		}
		unbonding := func(p *query.PageRequest) proto.Message {
			return &staking.QueryValidatorUnbondingDelegationsRequest{ValidatorAddr: address, Pagination: p}
		}
		if i <= len(bad) || i > len(bad)+2 {
			ask(q+"ValidatorDelegations", delegations(nil))
			ask(q+"ValidatorUnbondingDelegations", unbonding(nil))
			continue
		}
		pages(q+"ValidatorDelegations", delegations, func(bz []byte) *query.PageResponse {
			var r staking.QueryValidatorDelegationsResponse
			must(0, r.Unmarshal(bz))
			return r.Pagination
		})
		pages(q+"ValidatorUnbondingDelegations", unbonding, func(bz []byte) *query.PageResponse {
			var r staking.QueryValidatorUnbondingDelegationsResponse
			must(0, r.Unmarshal(bz))
			return r.Pagination
		})
	}
	for i, address := range append(append([]string{}, delegators...), bad...) {
		delegations := func(p *query.PageRequest) proto.Message {
			return &staking.QueryDelegatorDelegationsRequest{DelegatorAddr: address, Pagination: p}
		}
		unbonding := func(p *query.PageRequest) proto.Message {
			return &staking.QueryDelegatorUnbondingDelegationsRequest{DelegatorAddr: address, Pagination: p}
		}
		if i > 1 {
			ask(q+"DelegatorDelegations", delegations(nil))
			ask(q+"DelegatorUnbondingDelegations", unbonding(nil))
			continue
		}
		pages(q+"DelegatorDelegations", delegations, func(bz []byte) *query.PageResponse {
			var r staking.QueryDelegatorDelegationsResponse
			must(0, r.Unmarshal(bz))
			return r.Pagination
		})
		pages(q+"DelegatorUnbondingDelegations", unbonding, func(bz []byte) *query.PageResponse {
			var r staking.QueryDelegatorUnbondingDelegationsResponse
			must(0, r.Unmarshal(bz))
			return r.Pagination
		})
	}
	for _, r := range []staking.QueryRedelegationsRequest{
		{DstValidatorAddr: operators[1]},
		{DelegatorAddr: delegators[0], SrcValidatorAddr: operators[0]},
		{DelegatorAddr: delegators[0], SrcValidatorAddr: operators[0], DstValidatorAddr: operators[1]},
		{DelegatorAddr: delegators[0], SrcValidatorAddr: operators[1], DstValidatorAddr: operators[0]},
		{SrcValidatorAddr: operators[1], DstValidatorAddr: operators[0]},
		{DelegatorAddr: "nibi1nope"}, {SrcValidatorAddr: "nibi1nope"},
		{DelegatorAddr: "nibi1nope", SrcValidatorAddr: "nibi1nope", DstValidatorAddr: "nibi1nope"},
	} {
		ask(q+"Redelegations", &r)
	}
	for _, r := range []staking.QueryRedelegationsRequest{
		{}, {DelegatorAddr: delegators[0]}, {SrcValidatorAddr: operators[0]},
	} {
		pages(q+"Redelegations", func(p *query.PageRequest) proto.Message {
			r.Pagination = p
			return &r
		}, func(bz []byte) *query.PageResponse {
			var r staking.QueryRedelegationsResponse
			must(0, r.Unmarshal(bz))
			return r.Pagination
		})
	}

	if !cache.GetKVStore(node.UnsafeFindStoreKey("wasm")).Has([]byte("\x11x/gov")) {
		return out // The Rust node has no gov outside the contract.
	}
	const proposals = "/cosmos.gov.v1.Query/Proposals"
	for status := range int32(8) {
		ask(proposals, &gov.QueryProposalsRequest{ProposalStatus: gov.ProposalStatus(status)})
	}
	ask(proposals, &gov.QueryProposalsRequest{ProposalStatus: -1})
	people := append([]string{account(3).String(), "nibi1nope", operators[0]}, delegators...)
	for _, address := range people {
		ask(proposals, &gov.QueryProposalsRequest{Voter: address})
		ask(proposals, &gov.QueryProposalsRequest{Depositor: address})
		ask(proposals, &gov.QueryProposalsRequest{Voter: address, Depositor: address, ProposalStatus: gov.StatusVotingPeriod})
	}
	pages(proposals, func(p *query.PageRequest) proto.Message {
		return &gov.QueryProposalsRequest{Pagination: p}
	}, func(bz []byte) *query.PageResponse {
		var r gov.QueryProposalsResponse
		must(0, r.Unmarshal(bz))
		return r.Pagination
	})
	return out
}
