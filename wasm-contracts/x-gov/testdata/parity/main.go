// Command parity writes random governance states and the Go module's tally of
// them. The x-gov contract imports each state and must reach the same result.
//
//	go run ./wasm-contracts/x-gov/testdata/parity -n 24 -seed 1 \
//	  > wasm-contracts/x-gov/testdata/parity.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"time"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	v1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

// The proposal under tally. Others have a deposit period or a final result.
const votingID = 7

type validator struct {
	Operator string `json:"operator"`
	Tokens   string `json:"tokens"`
	Shares   string `json:"shares"`
}

// parityCase is one governance store and the staking state around it.
type parityCase struct {
	Records      [][2][]byte            `json:"records"`
	BondedTokens string                 `json:"bonded_tokens"`
	Validators   []validator            `json:"validators"`
	Delegations  map[string][][2]string `json:"delegations"`
	Passes       bool                   `json:"passes"`
	Burn         bool                   `json:"burn"`
	Result       v1.TallyResult         `json:"result"`
}

// staking answers the gov keeper from plain lists.
type staking struct {
	bonded      []stakingtypes.Validator
	delegations map[string][]stakingtypes.Delegation
	total       sdkmath.Int
}

func (s staking) IterateBondedValidatorsByPower(
	_ sdk.Context, fn func(int64, stakingtypes.ValidatorI) bool,
) {
	for i, val := range s.bonded {
		if fn(int64(i), val) {
			return
		}
	}
}

func (s staking) TotalBondedTokens(sdk.Context) sdkmath.Int { return s.total }

func (s staking) IterateDelegations(
	_ sdk.Context, addr sdk.AccAddress,
	fn func(int64, stakingtypes.DelegationI) bool,
) {
	for i, del := range s.delegations[addr.String()] {
		if fn(int64(i), del) {
			return
		}
	}
}

type accounts struct{ types.AccountKeeper }

func (accounts) GetModuleAddress(name string) sdk.AccAddress {
	return authtypes.NewModuleAddress(name)
}

func address(r *rand.Rand) sdk.AccAddress {
	size := 20
	if r.Intn(5) == 0 {
		size = 32 // a contract
	}
	bz := make([]byte, size)
	r.Read(bz)
	return bz
}

// amount returns a number with a random count of digits, so that small values
// reach rounding ties and large ones reach realistic stake.
func amount(r *rand.Rand, maxDigits int) sdkmath.Int {
	n := int64(1)
	for range r.Intn(maxDigits) + 1 {
		n = n*10 + int64(r.Intn(10))
	}
	return sdkmath.NewInt(n)
}

func options(r *rand.Rand) v1.WeightedVoteOptions {
	all := []v1.VoteOption{
		v1.OptionYes, v1.OptionAbstain, v1.OptionNo, v1.OptionNoWithVeto,
	}
	r.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	split := [][]string{
		{"1"}, {"1.0"}, {"1.000000000000000000"},
		{"0.5", "0.50"}, {"+0.25", "0.75"},
		{"0.333333333333333333", "0.333333333333333333", "0.333333333333333334"},
		{"0.1", "0.2", "0.3", "0.4"},
		{"0.000000000000000001", "0.999999999999999999"},
	}[r.Intn(8)]
	var out v1.WeightedVoteOptions
	for i, weight := range split {
		option := all[i]
		if r.Intn(2) == 0 && len(split) == 1 {
			option = v1.OptionYes
		}
		out = append(out, &v1.WeightedVoteOption{Option: option, Weight: weight})
	}
	return out
}

func pick(r *rand.Rand, values ...string) string {
	return values[r.Intn(len(values))]
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func generate(r *rand.Rand) parityCase {
	sk := staking{
		delegations: map[string][]stakingtypes.Delegation{},
		total:       sdkmath.ZeroInt(),
	}
	digits := []int{1, 4, 17}[r.Intn(3)]

	// Voters are validators and other accounts. The rest only delegate.
	var voters []sdk.AccAddress
	for range r.Intn(8) {
		voters = append(voters, address(r))
	}
	var operators []sdk.AccAddress
	for range r.Intn(5) + 1 {
		operator := address(r)
		operators = append(operators, operator)
		if r.Intn(2) == 0 {
			voters = append(voters, operator)
		}
	}
	for i, operator := range operators {
		shares := sdk.ZeroDec()
		if r.Intn(3) > 0 {
			shares = sdk.NewDecFromInt(amount(r, digits)) // silent delegators
		}
		for _, voter := range voters {
			if r.Intn(2) == 0 {
				continue
			}
			part := sdk.NewDecFromIntWithPrec(amount(r, digits), int64(r.Intn(3)))
			if r.Intn(3) == 0 {
				part = sdk.NewDecFromInt(amount(r, digits)).QuoInt64(3)
			}
			shares = shares.Add(part)
			sk.delegations[voter.String()] = append(
				sk.delegations[voter.String()],
				stakingtypes.NewDelegation(voter, operator.Bytes(), part),
			)
		}
		// The last of several validators is not bonded.
		if shares.IsZero() || (i > 0 && i == len(operators)-1) {
			continue
		}
		tokens := shares.TruncateInt()
		if r.Intn(2) == 0 { // slashed
			tokens = shares.MulInt64(int64(r.Intn(1000))).QuoInt64(1000).TruncateInt()
		}
		sk.total = sk.total.Add(tokens)
		sk.bonded = append(sk.bonded, stakingtypes.Validator{
			OperatorAddress: sdk.ValAddress(operator).String(),
			Status:          stakingtypes.Bonded,
			Tokens:          tokens,
			DelegatorShares: shares,
		})
	}

	registry := codectypes.NewInterfaceRegistry()
	v1.RegisterInterfaces(registry)
	banktypes.RegisterInterfaces(registry)
	key := sdk.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContext(key, sdk.NewTransientStoreKey("transient"))
	gov := authtypes.NewModuleAddress(types.ModuleName)
	k := keeper.NewKeeper(
		codec.NewProtoCodec(registry), key, accounts{}, nil, sk,
		baseapp.NewMsgServiceRouter(), types.DefaultConfig(), gov.String(),
	)

	params := v1.DefaultParams()
	params.Quorum = pick(r, "0", "0.2", "0.334", "0.5", "1")
	params.Threshold = pick(r, "0.25", "0.5", "0.500000000000000001", "1")
	params.VetoThreshold = pick(r, "0.1", "0.334", "1")
	params.BurnVoteQuorum = r.Intn(2) == 0
	params.BurnVoteVeto = r.Intn(2) == 0
	must(k.SetParams(ctx, params))
	k.SetProposalID(ctx, votingID+1)

	now := time.Unix(1_790_000_000, int64(r.Intn(1e9))).UTC()
	end := now.Add(4 * 24 * time.Hour)
	coins := func() sdk.Coins {
		return sdk.NewCoins(sdk.NewCoin("unibi", amount(r, 12)))
	}
	var voting v1.Proposal
	for _, status := range []v1.ProposalStatus{
		v1.StatusPassed, v1.StatusDepositPeriod, v1.StatusVotingPeriod,
	} {
		id := map[v1.ProposalStatus]uint64{
			v1.StatusPassed: 2, v1.StatusDepositPeriod: 5,
			v1.StatusVotingPeriod: votingID,
		}[status]
		send := banktypes.NewMsgSend(gov, address(r), coins())
		proposal, err := v1.NewProposal(
			[]sdk.Msg{send}, id, now, end, "meta", "Title", "Summary", address(r),
		)
		must(err)
		proposal.Status = status
		if status != v1.StatusPassed {
			for range r.Intn(3) + 1 {
				deposit := v1.NewDeposit(id, address(r), coins())
				k.SetDeposit(ctx, deposit)
				proposal.TotalDeposit = sdk.NewCoins(proposal.TotalDeposit...).
					Add(deposit.Amount...)
			}
		}
		switch status {
		case v1.StatusPassed:
			tally := v1.NewTallyResult(
				amount(r, 9), amount(r, 9), amount(r, 9), amount(r, 9),
			)
			proposal.FinalTallyResult = &tally
			proposal.VotingStartTime, proposal.VotingEndTime = &now, &end
		case v1.StatusDepositPeriod:
			k.InsertInactiveProposalQueue(ctx, id, end)
		case v1.StatusVotingPeriod:
			proposal.VotingStartTime, proposal.VotingEndTime = &now, &end
			k.InsertActiveProposalQueue(ctx, id, end)
			voting = proposal
		}
		k.SetProposal(ctx, proposal)
	}
	for _, voter := range voters {
		k.SetVote(ctx, v1.NewVote(votingID, voter, options(r), pick(r, "", "why")))
	}

	out := parityCase{
		BondedTokens: sk.total.String(),
		Validators:   []validator{},
		Delegations:  map[string][][2]string{},
	}
	iter := ctx.KVStore(key).Iterator(nil, nil)
	for ; iter.Valid(); iter.Next() {
		out.Records = append(out.Records, [2][]byte{iter.Key(), iter.Value()})
	}
	must(iter.Close())
	for _, val := range sk.bonded {
		out.Validators = append(out.Validators, validator{
			val.OperatorAddress, val.Tokens.String(), val.DelegatorShares.String(),
		})
	}
	for addr, dels := range sk.delegations {
		for _, del := range dels {
			out.Delegations[addr] = append(out.Delegations[addr],
				[2]string{del.ValidatorAddress, del.Shares.String()})
		}
	}
	out.Passes, out.Burn, out.Result = k.Tally(ctx, voting)
	return out
}

func main() {
	count := flag.Int("n", 24, "number of cases")
	seed := flag.Int64("seed", 1, "random seed")
	flag.Parse()

	config := sdk.GetConfig()
	config.SetBech32PrefixForAccount("nibi", "nibipub")
	config.SetBech32PrefixForValidator("nibivaloper", "nibivaloperpub")

	r := rand.New(rand.NewSource(*seed))
	encoder := json.NewEncoder(os.Stdout)
	for i := range *count {
		if i == 0 {
			fmt.Print("[")
		} else {
			fmt.Print(",")
		}
		must(encoder.Encode(generate(r)))
	}
	fmt.Println("]")
}
