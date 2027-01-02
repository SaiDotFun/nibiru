package gov

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	v1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// Storage keys of wasm-contracts/x-gov, declared in its src/state.rs.
var (
	paramsKey           = mapping.ItemKey("params")
	nextProposalIDKey   = mapping.ItemKey("next_proposal_id")
	closingKey          = mapping.ItemKey("closing")
	proposalsPrefix     = mapping.MapKey("proposals", nil)
	inactiveQueuePrefix = queuePrefix("inactive_queue")
	activeQueuePrefix   = queuePrefix("active_queue")
)

func queuePrefix(name string) []byte {
	return mapping.MapKey(name, make([]byte, 8), nil)[:len(name)+4]
}

func messageChunkPrefix(id uint64) []byte {
	return mapping.MapKey("messages", mapping.U64Key(id), nil)
}

func votesPrefix(id uint64) []byte {
	return mapping.MapKey("votes", mapping.U64Key(id), nil)
}

func depositsPrefix(id uint64) []byte {
	return mapping.MapKey("deposits", mapping.U64Key(id), nil)
}

// The record types list their fields in the contract's order, because genesis
// import compares the encoded bytes.

type paramsRecord struct {
	MinDeposit                 sdk.Coins `json:"min_deposit"`
	MaxDepositPeriodNanos      int64     `json:"max_deposit_period_nanos,string"`
	VotingPeriodNanos          int64     `json:"voting_period_nanos,string"`
	Quorum                     string    `json:"quorum"`
	Threshold                  string    `json:"threshold"`
	VetoThreshold              string    `json:"veto_threshold"`
	MinInitialDepositRatio     string    `json:"min_initial_deposit_ratio"`
	BurnVoteQuorum             bool      `json:"burn_vote_quorum"`
	BurnProposalDepositPrevote bool      `json:"burn_proposal_deposit_prevote"`
	BurnVoteVeto               bool      `json:"burn_vote_veto"`
}

func newParamsRecord(p v1.Params) paramsRecord {
	period := func(d *time.Duration) int64 {
		if d == nil {
			return 0
		}
		return d.Nanoseconds()
	}
	return paramsRecord{
		MinDeposit:                 p.MinDeposit,
		MaxDepositPeriodNanos:      period(p.MaxDepositPeriod),
		VotingPeriodNanos:          period(p.VotingPeriod),
		Quorum:                     p.Quorum,
		Threshold:                  p.Threshold,
		VetoThreshold:              p.VetoThreshold,
		MinInitialDepositRatio:     p.MinInitialDepositRatio,
		BurnVoteQuorum:             p.BurnVoteQuorum,
		BurnProposalDepositPrevote: p.BurnProposalDepositPrevote,
		BurnVoteVeto:               p.BurnVoteVeto,
	}
}

func (r paramsRecord) sdk() v1.Params {
	return v1.NewParams(
		r.MinDeposit, time.Duration(r.MaxDepositPeriodNanos), time.Duration(r.VotingPeriodNanos),
		r.Quorum, r.Threshold, r.VetoThreshold, r.MinInitialDepositRatio,
		r.BurnProposalDepositPrevote, r.BurnVoteQuorum, r.BurnVoteVeto,
	)
}

type tallyRecord struct {
	Yes        string `json:"yes"`
	Abstain    string `json:"abstain"`
	No         string `json:"no"`
	NoWithVeto string `json:"no_with_veto"`
}

func (r tallyRecord) sdk() *v1.TallyResult {
	return &v1.TallyResult{YesCount: r.Yes, AbstainCount: r.Abstain, NoCount: r.No, NoWithVetoCount: r.NoWithVeto}
}

var statusNames = map[v1.ProposalStatus]string{
	v1.StatusDepositPeriod: "deposit_period",
	v1.StatusVotingPeriod:  "voting_period",
	v1.StatusPassed:        "passed",
	v1.StatusRejected:      "rejected",
	v1.StatusFailed:        "failed",
}

var optionNames = map[v1.VoteOption]string{
	v1.OptionYes:        "yes",
	v1.OptionAbstain:    "abstain",
	v1.OptionNo:         "no",
	v1.OptionNoWithVeto: "no_with_veto",
}

func keyOf[K comparable](names map[K]string, name string) (key K, err error) {
	for key, candidate := range names {
		if candidate == name {
			return key, nil
		}
	}
	return key, fmt.Errorf("unknown x-gov value %q", name)
}

type proposalRecord struct {
	ID               uint64      `json:"id"`
	Status           string      `json:"status"`
	FinalTallyResult tallyRecord `json:"final_tally_result"`
	SubmitTime       int64       `json:"submit_time,string"`
	DepositEndTime   int64       `json:"deposit_end_time,string"`
	TotalDeposit     sdk.Coins   `json:"total_deposit"`
	VotingStartTime  *int64      `json:"voting_start_time,string"`
	VotingEndTime    *int64      `json:"voting_end_time,string"`
	Metadata         string      `json:"metadata"`
	Title            string      `json:"title"`
	Summary          string      `json:"summary"`
	Proposer         string      `json:"proposer"`
}

// unixNanos returns nil for a missing time. Old proposals can hold Go's zero
// time, which has no nanosecond form.
func unixNanos(t *time.Time) *int64 {
	if t == nil || t.IsZero() {
		return nil
	}
	n := t.UnixNano()
	return &n
}

func newProposalRecord(p v1.Proposal) (proposalRecord, error) {
	status, ok := statusNames[p.Status]
	if !ok {
		return proposalRecord{}, fmt.Errorf("proposal %d has unknown status %d", p.Id, p.Status)
	}
	tally := v1.EmptyTallyResult()
	if p.FinalTallyResult != nil {
		tally = *p.FinalTallyResult
	}
	required := func(t *time.Time) int64 {
		if n := unixNanos(t); n != nil {
			return *n
		}
		return 0
	}
	return proposalRecord{
		ID:     p.Id,
		Status: status,
		FinalTallyResult: tallyRecord{
			Yes:        cmp.Or(tally.YesCount, "0"),
			Abstain:    cmp.Or(tally.AbstainCount, "0"),
			No:         cmp.Or(tally.NoCount, "0"),
			NoWithVeto: cmp.Or(tally.NoWithVetoCount, "0"),
		},
		SubmitTime:      required(p.SubmitTime),
		DepositEndTime:  required(p.DepositEndTime),
		TotalDeposit:    p.TotalDeposit,
		VotingStartTime: unixNanos(p.VotingStartTime),
		VotingEndTime:   unixNanos(p.VotingEndTime),
		Metadata:        p.Metadata,
		Title:           p.Title,
		Summary:         p.Summary,
		Proposer:        p.Proposer,
	}, nil
}

func (r proposalRecord) sdk() (*v1.Proposal, error) {
	status, err := keyOf(statusNames, r.Status)
	if err != nil {
		return nil, err
	}
	at := func(n *int64) *time.Time {
		if n == nil {
			return nil
		}
		t := time.Unix(0, *n).UTC()
		return &t
	}
	return &v1.Proposal{
		Id:               r.ID,
		Status:           status,
		FinalTallyResult: r.FinalTallyResult.sdk(),
		SubmitTime:       at(&r.SubmitTime),
		DepositEndTime:   at(&r.DepositEndTime),
		TotalDeposit:     r.TotalDeposit,
		VotingStartTime:  at(r.VotingStartTime),
		VotingEndTime:    at(r.VotingEndTime),
		Metadata:         r.Metadata,
		Title:            r.Title,
		Summary:          r.Summary,
		Proposer:         r.Proposer,
	}, nil
}

type optionRecord struct {
	Option string `json:"option"`
	Weight string `json:"weight"`
}

type voteRecord struct {
	Options  []optionRecord `json:"options"`
	Metadata string         `json:"metadata"`
}

func newVoteRecord(options []*v1.WeightedVoteOption, metadata string) (voteRecord, error) {
	record := voteRecord{Options: make([]optionRecord, len(options)), Metadata: metadata}
	for i, option := range options {
		name, ok := optionNames[option.Option]
		if !ok {
			return record, govtypes.ErrInvalidVote.Wrap(option.String())
		}
		record.Options[i] = optionRecord{Option: name, Weight: option.Weight}
	}
	return record, nil
}

func (r voteRecord) sdk(id uint64, voter string) (*v1.Vote, error) {
	vote := &v1.Vote{ProposalId: id, Voter: voter, Metadata: r.Metadata}
	for _, option := range r.Options {
		value, err := keyOf(optionNames, option.Option)
		if err != nil {
			return nil, err
		}
		vote.Options = append(vote.Options, &v1.WeightedVoteOption{Option: value, Weight: option.Weight})
	}
	return vote, nil
}

// messageChunkBytes keeps one value under the VM's 128 KiB limit. It must
// equal MESSAGE_CHUNK_BYTES in the contract.
const messageChunkBytes = 100 * 1024

// encodeJSON writes text the way the contract does, without HTML escapes.
func encodeJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(value)
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), err
}

// records streams the Go module's state in the contract's layout.
func (k Keeper) records(ctx sdk.Context, emit xcontract.Emit) error {
	store := ctx.KVStore(k.storeKey)
	discard := func(_, _ []byte) error { return nil }
	totals, err := mapping.MapGov(store, discard)
	if err != nil {
		return err
	}
	// Anyone may send coins to the gov account, so it can hold more.
	held := k.bank.GetAllBalances(ctx, mapping.GovModuleAddr)
	if !held.IsAllGTE(totals.Deposits) {
		return fmt.Errorf("gov account holds %s, less than its deposits %s", held, totals.Deposits)
	}
	put := func(key []byte, value any) error {
		bz, err := encodeJSON(value)
		if err != nil {
			return err
		}
		return emit(key, bz)
	}

	nextID, err := k.native.GetProposalID(ctx)
	if err != nil {
		return err
	}
	if err := put(nextProposalIDKey, nextID); err != nil {
		return err
	}
	if err := put(paramsKey, newParamsRecord(k.native.GetParams(ctx))); err != nil {
		return err
	}

	each := func(prefix []byte, handle func(value []byte) error) error {
		iter := storetypes.KVStorePrefixIterator(store, prefix)
		defer iter.Close()
		for ; iter.Valid(); iter.Next() {
			if err := handle(iter.Value()); err != nil {
				return err
			}
		}
		return nil
	}
	// Plain protobuf decoding keeps messages whose type is no longer registered.
	err = each(govtypes.ProposalsKeyPrefix, func(value []byte) error {
		var p v1.Proposal
		if err := p.Unmarshal(value); err != nil {
			return err
		}
		record, err := newProposalRecord(p)
		if err != nil {
			return err
		}
		if err := put(mapping.MapKey("proposals", mapping.U64Key(p.Id)), record); err != nil {
			return err
		}
		messages, err := (&v1.MsgSubmitProposal{Messages: p.Messages}).Marshal()
		if err != nil {
			return err
		}
		for index := uint32(0); len(messages) > 0; index++ {
			size := min(len(messages), messageChunkBytes)
			key := binary.BigEndian.AppendUint32(messageChunkPrefix(p.Id), index)
			if err := emit(key, messages[:size]); err != nil {
				return err
			}
			messages = messages[size:]
		}
		switch p.Status {
		case v1.StatusDepositPeriod:
			return emit(queueKey(inactiveQueuePrefix, *p.DepositEndTime, p.Id), []byte("{}"))
		case v1.StatusVotingPeriod:
			return emit(queueKey(activeQueuePrefix, *p.VotingEndTime, p.Id), []byte("{}"))
		}
		return nil
	})
	if err != nil {
		return err
	}
	err = each(govtypes.DepositsKeyPrefix, func(value []byte) error {
		var d v1.Deposit
		if err := d.Unmarshal(value); err != nil {
			return err
		}
		return put(append(depositsPrefix(d.ProposalId), d.Depositor...), sdk.Coins(d.Amount))
	})
	if err != nil {
		return err
	}
	return each(govtypes.VotesKeyPrefix, func(value []byte) error {
		var v v1.Vote
		if err := v.Unmarshal(value); err != nil {
			return err
		}
		record, err := newVoteRecord(v.Options, v.Metadata)
		if err != nil {
			return err
		}
		return put(append(votesPrefix(v.ProposalId), v.Voter...), record)
	})
}

func queueKey(prefix []byte, end time.Time, id uint64) []byte {
	key := append(bytes.Clone(prefix), mapping.U64Key(uint64(end.UnixNano()))...)
	return append(key, mapping.U64Key(id)...)
}
