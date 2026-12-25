package gov

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sdkmath "cosmossdk.io/math"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	sdkgov "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov"
	govkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/keeper"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	v1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1beta1"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const artifacts = "../../wasm-contracts/artifacts"

var seeds = flag.Int64("seeds", 4, "random sequences to compare")

func readArtifact(t *testing.T, name string) []byte {
	code, err := os.ReadFile(filepath.Join(artifacts, name))
	if os.IsNotExist(err) {
		t.Skipf("missing %s in %s; see wasm-contracts/x-gov/README.md", name, artifacts)
	}
	require.NoError(t, err)
	return code
}

func unibi(amount int64) sdk.Coins {
	return sdk.NewCoins(sdk.NewInt64Coin("unibi", amount))
}

// parity applies the same actions to the native module (branch 0) and to the
// contract (branch 1), and compares everything a client can see.
type parity struct {
	*testing.T
	app     *app.NibiruApp
	k       Keeper
	msgs    v1.MsgServer
	queries v1.QueryServer
	ctx     []sdk.Context
	addrs   []sdk.AccAddress
	now     time.Time
}

func newParity(t *testing.T) *parity {
	code := readArtifact(t, "x_gov.wasm")
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	k := NewKeeper(nibiru.AppCodec(), nibiru.GovKeeper, nibiru.BankKeeper, &nibiru.WasmKeeper,
		nibiru.GetKey(govtypes.StoreKey), nibiru.GetKey(wasmtypes.StoreKey), func() []byte { return code })
	_, addrs := testutil.PrivKeyAddressPairs(5)
	p := &parity{
		T: t, app: nibiru, k: k, msgs: NewMsgServer(k), queries: NewQueryServer(k),
		ctx: []sdk.Context{ctx}, now: ctx.BlockTime(),
	}

	validator := nibiru.StakingKeeper.GetBondedValidatorsByPower(ctx)[0]
	for i, addr := range addrs {
		require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, addr, unibi(3e9)))
		if i < 3 {
			// Uneven stakes, so that weighted votes produce fractions.
			amount := sdkmath.NewInt(int64(i+1) * 333_333_337)
			_, err := nibiru.StakingKeeper.Delegate(ctx, addr, amount, stakingtypes.Unbonded, validator, true)
			require.NoError(t, err)
			validator, _ = nibiru.StakingKeeper.GetValidator(ctx, validator.GetOperator())
		}
	}
	require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, ctx, govtypes.ModuleName, unibi(1_000)))
	// The validator's own account votes for everyone who does not.
	operator := sdk.AccAddress(validator.GetOperator())
	require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, operator, unibi(1e9)))
	p.addrs = append(addrs, operator)
	return p
}

// activate splits the chain in two and moves one branch to the contract.
func (p *parity) activate() {
	native, _ := p.ctx[0].CacheContext()
	contract, _ := p.ctx[0].CacheContext()
	before := p.genesis(native)

	staking := readArtifact(p.T, "x_gov_staking_fixture.wasm")
	creator := authtypes.NewModuleAddress("x-staking-fixture")
	wasm := wasmkeeper.NewGovPermissionKeeper(&p.app.WasmKeeper)
	codeID, _, err := wasm.Create(contract, creator, staking, &wasmtypes.AccessConfig{
		Permission: wasmtypes.AccessTypeNobody,
	})
	require.NoError(p, err)
	addr, _, err := wasm.Instantiate(contract, codeID, creator, nil, p.stakingFixture(contract), "x-staking", nil)
	require.NoError(p, err)
	require.NoError(p, p.app.WasmKeeper.RegisterXContract(contract, stakingRole, addr))

	require.NoError(p, p.k.ActivateContract(contract))
	require.Equal(p, before, p.genesis(contract), "imported state")
	iter := contract.KVStore(p.k.storeKey).Iterator(nil, nil)
	require.False(p, iter.Valid(), "native state remains")
	iter.Close()
	p.ctx = []sdk.Context{native, contract}
}

// stakingFixture copies the native stake into the fixture's message.
func (p *parity) stakingFixture(ctx sdk.Context) []byte {
	type validator struct {
		Operator string `json:"operator"`
		Tokens   string `json:"tokens"`
		Shares   string `json:"shares"`
	}
	validators := []validator{}
	p.app.StakingKeeper.IterateBondedValidatorsByPower(ctx, func(_ int64, v stakingtypes.ValidatorI) bool {
		validators = append(validators, validator{
			v.GetOperator().String(), v.GetBondedTokens().String(), v.GetDelegatorShares().String(),
		})
		return false
	})
	delegations := map[string][][2]string{}
	for _, d := range p.app.StakingKeeper.GetAllDelegations(ctx) {
		delegations[d.DelegatorAddress] = append(delegations[d.DelegatorAddress],
			[2]string{d.ValidatorAddress, d.Shares.String()})
	}
	msg, err := json.Marshal(map[string]any{
		"validators": map[string]any{
			"bonded_tokens": p.app.StakingKeeper.TotalBondedTokens(ctx).String(),
			"validators":    validators,
		},
		"delegations": delegations,
	})
	require.NoError(p, err)
	return msg
}

// genesis exports the module as text. Deposits and votes are sorted, because
// the contract orders them by address text and Go by address bytes.
func (p *parity) genesis(ctx sdk.Context) string {
	var state *v1.GenesisState
	if _, active := p.k.contractAddr(ctx); active {
		var err error
		state, err = p.k.contractGenesis(ctx)
		require.NoError(p, err)
	} else {
		state = sdkgov.ExportGenesis(ctx, p.app.GovKeeper)
	}
	slices.SortFunc(state.Deposits, func(a, b *v1.Deposit) int { return strings.Compare(a.String(), b.String()) })
	slices.SortFunc(state.Votes, func(a, b *v1.Vote) int { return strings.Compare(a.String(), b.String()) })
	return string(p.app.AppCodec().MustMarshalJSON(state))
}

// both runs an action on every branch and requires the same result, events
// and balances. A failed action or a query leaves no changes, as on a node.
func (p *parity) both(name string, action func(ctx sdk.Context) (any, error)) error {
	var first string
	var firstErr error
	for i, ctx := range p.ctx {
		cache, commit := ctx.WithBlockTime(p.now).CacheContext()
		response, err := action(cache)
		seen := fmt.Sprintf("failed: %t\n", err != nil)
		if err == nil {
			if !strings.HasPrefix(name, "query ") {
				commit()
			}
			seen += fmt.Sprintf("response: %+v\n", response)
			var events []string
			for _, event := range cache.EventManager().Events() {
				text := fmt.Sprintf("event %s:", event.Type)
				for _, attribute := range event.Attributes {
					text += fmt.Sprintf(" %s=%q", attribute.Key, attribute.Value)
				}
				events = append(events, text)
			}
			if name == "end block" {
				// Refunds follow the order of deposits, which differs as in genesis.
				slices.Sort(events)
			}
			seen += strings.Join(events, "\n") + "\n"
		}
		for _, addr := range append(p.addrs, authtypes.NewModuleAddress(govtypes.ModuleName)) {
			seen += fmt.Sprintf("balance %s: %s\n", addr, p.app.BankKeeper.GetAllBalances(ctx, addr))
		}
		seen += "supply: " + p.app.BankKeeper.GetSupply(ctx, "unibi").String()
		if i == 0 {
			first, firstErr = seen, err
		} else {
			require.Equal(p, first, seen, "%s\nnative error: %v\ncontract error: %v", name, firstErr, err)
		}
	}
	return firstErr
}

// send delivers a message the way a transaction does, basic checks first.
func (p *parity) send(msg sdk.Msg) error {
	if err := msg.ValidateBasic(); err != nil {
		return err
	}
	return p.both(sdk.MsgTypeURL(msg)+" "+fmt.Sprint(msg), func(ctx sdk.Context) (any, error) {
		goCtx := sdk.WrapSDKContext(ctx)
		switch msg := msg.(type) {
		case *v1.MsgSubmitProposal:
			return p.msgs.SubmitProposal(goCtx, msg)
		case *v1.MsgDeposit:
			return p.msgs.Deposit(goCtx, msg)
		case *v1.MsgVote:
			return p.msgs.Vote(goCtx, msg)
		case *v1.MsgVoteWeighted:
			return p.msgs.VoteWeighted(goCtx, msg)
		case *v1.MsgUpdateParams:
			return p.msgs.UpdateParams(goCtx, msg)
		default:
			panic("unknown message")
		}
	})
}

func (p *parity) endBlock(after time.Duration) {
	p.now = p.now.Add(after)
	require.NoError(p, p.both("end block", func(ctx sdk.Context) (any, error) {
		p.k.EndBlock(ctx)
		return nil, nil
	}))
	if len(p.ctx) == 2 {
		require.Equal(p, p.genesis(p.ctx[0]), p.genesis(p.ctx[1]))
	}
}

// compareQueries checks the responses that genesis does not cover.
func (p *parity) compareQueries(r *rand.Rand, lastID uint64) {
	page := &query.PageRequest{Limit: uint64(1 + r.Intn(4)), Reverse: r.Intn(2) == 0, CountTotal: r.Intn(2) == 0}
	addr := p.addrs[r.Intn(len(p.addrs))].String()
	filter := &v1.QueryProposalsRequest{Pagination: page, ProposalStatus: v1.ProposalStatus(r.Intn(6))}
	if r.Intn(3) == 0 {
		filter.Voter = addr
	}
	if r.Intn(3) == 0 {
		filter.Depositor = addr
	}
	id := uint64(r.Int63n(int64(lastID) + 2))
	ask := func(name string, run func(ctx sdk.Context) (any, error)) {
		_ = p.both("query "+name, func(ctx sdk.Context) (any, error) { return run(ctx) })
	}
	ask("proposals", func(ctx sdk.Context) (any, error) { return p.queries.Proposals(ctx, filter) })
	ask("proposal", func(ctx sdk.Context) (any, error) {
		return p.queries.Proposal(ctx, &v1.QueryProposalRequest{ProposalId: id})
	})
	ask("tally", func(ctx sdk.Context) (any, error) {
		return p.queries.TallyResult(ctx, &v1.QueryTallyResultRequest{ProposalId: id})
	})
	ask("vote", func(ctx sdk.Context) (any, error) {
		return p.queries.Vote(ctx, &v1.QueryVoteRequest{ProposalId: id, Voter: addr})
	})
	ask("deposit", func(ctx sdk.Context) (any, error) {
		return p.queries.Deposit(ctx, &v1.QueryDepositRequest{ProposalId: id, Depositor: addr})
	})
	ask("params", func(ctx sdk.Context) (any, error) {
		return p.queries.Params(ctx, &v1.QueryParamsRequest{ParamsType: v1.ParamTallying})
	})
}

func (p *parity) randomMessages(r *rand.Rand) []sdk.Msg {
	gov := authtypes.NewModuleAddress(govtypes.ModuleName)
	send := func(from sdk.AccAddress, amount int64) sdk.Msg {
		return banktypes.NewMsgSend(from, p.addrs[0], unibi(amount))
	}
	switch r.Intn(6) {
	case 0:
		return nil
	case 1:
		// The second message fails, so the first must not take effect.
		return []sdk.Msg{send(gov, 1), send(gov, 1e15)}
	case 2:
		return []sdk.Msg{send(p.addrs[1], 1)} // wrong signer
	case 3:
		legacy, err := v1.NewLegacyContent(v1beta1.NewTextProposal("Title", "description"), gov.String())
		require.NoError(p, err)
		return []sdk.Msg{legacy}
	default:
		return []sdk.Msg{send(gov, 2), send(gov, 3)}
	}
}

func (p *parity) randomStep(r *rand.Rand, lastID *uint64) {
	sender := p.addrs[r.Intn(len(p.addrs))]
	id := uint64(1 + r.Int63n(int64(*lastID)+1))
	amount := []int64{0, 1, 400_000, 1e6, 2e6, 1e12}[r.Intn(6)]
	switch r.Intn(10) {
	case 0, 1:
		title := []string{"Plan <a> & \"b\" é", strings.Repeat("x", 256)}[min(1, r.Intn(8)/7)]
		msg, err := v1.NewMsgSubmitProposal(p.randomMessages(r), unibi(amount), sender.String(), "ipfs://x", title, "summary")
		require.NoError(p, err)
		if p.send(msg) == nil {
			*lastID++
		}
	case 2, 3:
		_ = p.send(v1.NewMsgDeposit(sender, id, unibi(amount)))
	case 4, 5:
		_ = p.send(v1.NewMsgVote(sender, id, v1.VoteOption(1+r.Intn(4)), ""))
	case 6:
		weight := sdk.NewDecWithPrec(1+r.Int63n(998), 3)
		_ = p.send(v1.NewMsgVoteWeighted(sender, id, v1.WeightedVoteOptions{
			v1.NewWeightedVoteOption(v1.OptionYes, weight),
			v1.NewWeightedVoteOption(v1.VoteOption(2+r.Intn(3)), sdk.OneDec().Sub(weight)),
		}, "why"))
	case 7:
		params := p.app.GovKeeper.GetParams(p.ctx[0])
		params.BurnProposalDepositPrevote = r.Intn(2) == 0
		params.BurnVoteQuorum = r.Intn(2) == 0
		params.MinInitialDepositRatio = []string{"0", "0.25", "0.3333333"}[r.Intn(3)]
		authority := p.app.GovKeeper.GetAuthority()
		if r.Intn(3) == 0 {
			authority = sender.String()
		}
		_ = p.send(&v1.MsgUpdateParams{Authority: authority, Params: params})
	default:
		p.endBlock(time.Duration(r.Intn(12)) * time.Second)
		if len(p.ctx) == 2 {
			p.compareQueries(r, *lastID)
		}
	}
}

// TestContractMatchesModule activates the contract in the middle of open
// deposit and voting periods, then continues on both branches.
func TestContractMatchesModule(t *testing.T) {
	for seed := int64(1); seed <= *seeds; seed++ {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			p := newParity(t)
			r := rand.New(rand.NewSource(seed))
			lastID := uint64(0)
			for range 60 {
				p.randomStep(r, &lastID)
			}
			p.activate()
			for range 200 {
				p.randomStep(r, &lastID)
			}
			// Close everything that is still open: two days of deposit period.
			p.endBlock(49 * time.Hour)
			p.endBlock(49 * time.Hour)

			outcomes := map[v1.ProposalStatus]int{}
			for _, proposal := range p.app.GovKeeper.GetProposals(p.ctx[0]) {
				outcomes[proposal.Status]++
			}
			t.Logf("%d proposals, outcomes %v", lastID, outcomes)
			require.Greater(t, lastID, uint64(10))
		})
	}
}

// TestGenesisRestoresContract restores native genesis beside contract state
// that the contract itself wrote, as an imported chain does.
func TestGenesisRestoresContract(t *testing.T) {
	p := newParity(t)
	r := rand.New(rand.NewSource(7))
	lastID := uint64(0)
	p.activate()
	for range 150 {
		p.randomStep(r, &lastID)
	}
	submit, err := v1.NewMsgSubmitProposal(p.randomMessages(rand.New(rand.NewSource(1))), unibi(1e6),
		p.addrs[0].String(), "ipfs://x", "Plan <a> & \"b\" é", "summary\n\ttabbed")
	require.NoError(t, err)
	require.NoError(t, p.send(submit))
	lastID++
	require.NoError(t, p.send(v1.NewMsgVote(p.addrs[1], lastID, v1.OptionNoWithVeto, "why <not>")))

	ctx := p.ctx[1].WithBlockTime(p.now)
	exported := p.genesis(ctx)
	require.Contains(t, exported, `"votes":[{`)

	// Native genesis requires the gov account to hold the deposits exactly.
	state, err := p.k.contractGenesis(ctx)
	require.NoError(t, err)
	var deposits sdk.Coins
	for _, deposit := range state.Deposits {
		deposits = deposits.Add(deposit.Amount...)
	}
	extra := p.app.BankKeeper.GetAllBalances(ctx, authtypes.NewModuleAddress(govtypes.ModuleName)).Sub(deposits...)
	require.NoError(t, p.app.BankKeeper.SendCoinsFromModuleToAccount(ctx, govtypes.ModuleName, p.addrs[0], extra))

	sdkgov.InitGenesis(ctx, p.app.AccountKeeper, p.app.BankKeeper, p.app.GovKeeper, state)
	require.NoError(t, p.k.InitContract(ctx))
	require.Equal(t, exported, p.genesis(ctx))

	// A genesis that disagrees with the contract is refused.
	state.StartingProposalId++
	sdkgov.InitGenesis(ctx, p.app.AccountKeeper, p.app.BankKeeper, p.app.GovKeeper, state)
	require.ErrorContains(t, p.k.InitContract(ctx), "differs from legacy state")
}

// TestInactiveContractKeepsGas compares the routing server with the native one
// before activation. Gas used is part of the block results hash.
func TestInactiveContractKeepsGas(t *testing.T) {
	p := newParity(t)
	native := govkeeper.NewMsgServerImpl(p.app.GovKeeper)
	proposer := p.addrs[0]
	submit, err := v1.NewMsgSubmitProposal(nil, unibi(1e6), proposer.String(), "ipfs://x", "title", "summary")
	require.NoError(t, err)
	gas := func(msgs v1.MsgServer) (used []uint64) {
		ctx, _ := p.ctx[0].CacheContext()
		step := func(run func(ctx sdk.Context) error) {
			metered := ctx.WithGasMeter(sdk.NewGasMeter(10_000_000))
			require.NoError(t, run(metered))
			used = append(used, metered.GasMeter().GasConsumed())
		}
		var id uint64
		step(func(ctx sdk.Context) error {
			response, err := msgs.SubmitProposal(ctx, submit)
			id = response.GetProposalId()
			return err
		})
		step(func(ctx sdk.Context) error {
			_, err := msgs.Deposit(ctx, v1.NewMsgDeposit(proposer, id, unibi(5)))
			return err
		})
		step(func(ctx sdk.Context) error {
			_, err := msgs.Vote(ctx, v1.NewMsgVote(proposer, id, v1.OptionYes, ""))
			return err
		})
		return used
	}
	require.Equal(t, gas(native), gas(p.msgs))
}

// TestActivationNeedsTheDeposits refuses a gov account that cannot repay them.
func TestActivationNeedsTheDeposits(t *testing.T) {
	p := newParity(t)
	submit, err := v1.NewMsgSubmitProposal(nil, unibi(1e6), p.addrs[0].String(), "ipfs://x", "title", "summary")
	require.NoError(t, err)
	require.NoError(t, p.send(submit))
	discard := func(_, _ []byte) error { return nil }
	require.NoError(t, p.k.records(p.ctx[0], discard))

	// The account starts with 1,000 unibi that belong to no deposit.
	require.NoError(t, p.app.BankKeeper.BurnCoins(p.ctx[0], govtypes.ModuleName, unibi(1_001)))
	require.ErrorContains(t, p.k.records(p.ctx[0], discard), "less than its deposits")
}

type rejectRefund struct {
	govtypes.BankKeeper
	recipient sdk.AccAddress
}

func (b rejectRefund) SendCoinsFromModuleToAccount(ctx sdk.Context, module string, to sdk.AccAddress, amount sdk.Coins) error {
	if to.Equals(b.recipient) {
		return fmt.Errorf("refund unavailable")
	}
	return b.BankKeeper.SendCoinsFromModuleToAccount(ctx, module, to, amount)
}

func TestEndBlockContinuesAfterFailedRefund(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	// One more depositor than fits in the first refund page.
	_, addrs := testutil.PrivKeyAddressPairs(52)
	slices.SortFunc(addrs, func(a, b sdk.AccAddress) int { return strings.Compare(a.String(), b.String()) })
	proposers := addrs[:2]
	params := chain.GovKeeper.GetParams(ctx)
	params.BurnProposalDepositPrevote = false
	params.MinInitialDepositRatio = "0"
	require.NoError(t, chain.GovKeeper.SetParams(ctx, params))
	msgs := govkeeper.NewMsgServerImpl(chain.GovKeeper)
	var ids []uint64
	for _, proposer := range proposers {
		require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, proposer, unibi(10)))
		msg, err := v1.NewMsgSubmitProposal(nil, unibi(10), proposer.String(), "ipfs://x", "title", "summary")
		require.NoError(t, err)
		res, err := msgs.SubmitProposal(ctx, msg)
		require.NoError(t, err)
		ids = append(ids, res.ProposalId)
	}

	for _, addr := range addrs[2:] {
		require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, addr, unibi(1)))
		_, err := msgs.Deposit(ctx, v1.NewMsgDeposit(addr, ids[0], unibi(1)))
		require.NoError(t, err)
	}

	// Expired deposit periods need a registered staking role but never query it.
	code, err := os.ReadFile("../../app/testdata/ext_raw_fixture.wasm")
	require.NoError(t, err)
	wasm := wasmkeeper.NewGovPermissionKeeper(&chain.WasmKeeper)
	creator := authtypes.NewModuleAddress("x-staking-fixture")
	id, _, err := wasm.Create(ctx, creator, code, nil)
	require.NoError(t, err)
	addr, _, err := wasm.Instantiate(ctx, id, creator, nil, []byte("{}"), "fixture", nil)
	require.NoError(t, err)
	require.NoError(t, chain.WasmKeeper.RegisterXContract(ctx, stakingRole, addr))
	k := NewKeeper(chain.AppCodec(), chain.GovKeeper, rejectRefund{chain.BankKeeper, addrs[len(addrs)-1]},
		&chain.WasmKeeper, chain.GetKey(govtypes.StoreKey), chain.GetKey(wasmtypes.StoreKey), ContractWasm)
	require.NoError(t, k.ActivateContract(ctx))
	ctx = ctx.WithBlockTime(ctx.BlockTime().Add(*params.MaxDepositPeriod))
	k.EndBlock(ctx)

	state, err := k.contractGenesis(ctx)
	require.NoError(t, err)
	require.Len(t, state.Proposals, 1)
	require.Equal(t, ids[0], state.Proposals[0].Id)
	require.Equal(t, v1.StatusFailed, state.Proposals[0].Status)
	require.Len(t, state.Deposits, 51)
	for _, deposit := range state.Deposits {
		require.Equal(t, ids[0], deposit.ProposalId)
	}
	require.Equal(t, unibi(60), chain.BankKeeper.GetAllBalances(ctx, authtypes.NewModuleAddress(govtypes.ModuleName)))
	require.True(t, chain.BankKeeper.GetAllBalances(ctx, proposers[0]).Empty())
	require.Equal(t, unibi(10), chain.BankKeeper.GetAllBalances(ctx, proposers[1]))
}
