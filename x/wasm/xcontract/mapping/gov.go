package mapping

import (
	"bytes"
	"fmt"
	"time"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	govv1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
)

// GovModuleAddr holds every deposit until it is refunded or burned.
var GovModuleAddr = authtypes.NewModuleAddress(govtypes.ModuleName)

// GovParams is x-gov's "params" item.
type GovParams struct {
	MinDeposit                 []Coin `json:"min_deposit"`
	MaxDepositPeriodNanos      string `json:"max_deposit_period_nanos"`
	VotingPeriodNanos          string `json:"voting_period_nanos"`
	Quorum                     string `json:"quorum"`
	Threshold                  string `json:"threshold"`
	VetoThreshold              string `json:"veto_threshold"`
	MinInitialDepositRatio     string `json:"min_initial_deposit_ratio"`
	BurnVoteQuorum             bool   `json:"burn_vote_quorum"`
	BurnProposalDepositPrevote bool   `json:"burn_proposal_deposit_prevote"`
	BurnVoteVeto               bool   `json:"burn_vote_veto"`
}

// AnyMsg is a proposal message kept in its protobuf form.
type AnyMsg struct {
	TypeURL string `json:"type_url"`
	Value   []byte `json:"value"`
}

type TallyResult struct {
	Yes        string `json:"yes"`
	Abstain    string `json:"abstain"`
	No         string `json:"no"`
	NoWithVeto string `json:"no_with_veto"`
}

// Proposal is an x-gov "proposals" entry. Times are nanosecond strings,
// empty when unset.
type Proposal struct {
	ID               uint64       `json:"id"`
	Messages         []AnyMsg     `json:"messages"`
	Status           string       `json:"status"`
	FinalTallyResult *TallyResult `json:"final_tally_result"`
	SubmitTime       string       `json:"submit_time"`
	DepositEndTime   string       `json:"deposit_end_time"`
	TotalDeposit     []Coin       `json:"total_deposit"`
	VotingStartTime  string       `json:"voting_start_time"`
	VotingEndTime    string       `json:"voting_end_time"`
	Metadata         string       `json:"metadata"`
	Title            string       `json:"title"`
	Summary          string       `json:"summary"`
	Proposer         string       `json:"proposer"`
}

type VoteOption struct {
	Option string `json:"option"`
	Weight string `json:"weight"`
}

type Vote struct {
	Options  []VoteOption `json:"options"`
	Metadata string       `json:"metadata"`
}

// GovTotals holds what the gov walk proves.
type GovTotals struct {
	Deposits  sdk.Coins // sum of every stored deposit
	Proposals uint64
	Votes     uint64
}

type govMapper struct {
	store    storetypes.KVStore
	out      Sink
	totalDep map[uint64]sdk.Coins // total_deposit of each proposal
	summed   map[uint64]sdk.Coins // sum of its stored deposits
	nextID   uint64
	maxID    uint64
	totals   GovTotals
}

// MapGov streams the x/gov store into x-gov records. It checks the queues
// against proposal status and times, and each proposal's stored deposits
// against its total deposit.
func MapGov(store storetypes.KVStore, out Sink) (GovTotals, error) {
	m := &govMapper{store: store, out: out, totalDep: map[uint64]sdk.Coins{}, summed: map[uint64]sdk.Coins{}}
	m.totals.Deposits = sdk.Coins{}
	if err := walk("gov", store, m.prefixes()); err != nil {
		return GovTotals{}, err
	}
	for id, sum := range m.summed {
		if sum.String() != m.totalDep[id].String() {
			return GovTotals{}, fmt.Errorf("gov: proposal %d deposits sum to %s, total deposit is %s", id, sum, m.totalDep[id])
		}
	}
	if m.totals.Proposals > 0 && m.nextID <= m.maxID {
		return GovTotals{}, fmt.Errorf("gov: next proposal id %d not above %d", m.nextID, m.maxID)
	}
	return m.totals, nil
}

func (m *govMapper) prefixes() []Prefix {
	return []Prefix{
		{Key: govtypes.ProposalsKeyPrefix, Name: "id", Action: Move, Target: "proposals",
			Meaning: "proposal (gov v1 Proposal)", handle: m.proposal},
		{Key: govtypes.ActiveProposalQueuePrefix, Name: "time|id", Action: Move, Target: "active_queue",
			Meaning: "proposals in voting, by voting end time; value is the id", handle: m.activeQueue},
		{Key: govtypes.InactiveProposalQueuePrefix, Name: "time|id", Action: Move, Target: "inactive_queue",
			Meaning: "proposals collecting deposits, by deposit end time; value is the id", handle: m.inactiveQueue},
		{Key: govtypes.ProposalIDKey, Exact: true, Action: Move, Target: "next_proposal_id",
			Meaning: "next proposal id (u64 big-endian)", handle: m.proposalID},
		{Key: govtypes.VotingPeriodProposalKeyPrefix, Name: "id", Action: Check,
			Meaning: "marker for proposals in voting; must match the status", handle: m.votingMarker},
		{Key: govtypes.DepositsKeyPrefix, Name: "id|len|depositor", Action: Move, Target: "deposits",
			Meaning: "deposit of one depositor (gov v1 Deposit)", handle: m.deposit},
		{Key: govtypes.VotesKeyPrefix, Name: "id|len|voter", Action: Move, Target: "votes",
			Meaning: "vote of one voter (gov v1 Vote)", handle: m.vote},
		{Key: govtypes.ParamsKey, Exact: true, Action: Move, Target: "params",
			Meaning: "gov v1 Params", handle: m.params},
	}
}

func optNanos(t *time.Time) (string, error) {
	if t == nil {
		return "", nil
	}
	return nanos(*t)
}

var statusNames = map[govv1.ProposalStatus]string{
	govv1.StatusDepositPeriod: "deposit_period",
	govv1.StatusVotingPeriod:  "voting_period",
	govv1.StatusPassed:        "passed",
	govv1.StatusRejected:      "rejected",
	govv1.StatusFailed:        "failed",
}

func (m *govMapper) getProposal(id uint64) (*govv1.Proposal, error) {
	bz := m.store.Get(govtypes.ProposalKey(id))
	if bz == nil {
		return nil, fmt.Errorf("no proposal %d", id)
	}
	var p govv1.Proposal
	return &p, p.Unmarshal(bz)
}

func (m *govMapper) proposal(rest, value []byte) error {
	id, tail, err := be64(rest)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	var p govv1.Proposal
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	if p.Id != id {
		return fmt.Errorf("proposal %d stored under %d", p.Id, id)
	}
	status, ok := statusNames[p.Status]
	if !ok {
		return fmt.Errorf("unknown proposal status %d", p.Status)
	}
	rec := Proposal{
		ID: id, Status: status, Messages: []AnyMsg{},
		TotalDeposit: coinsJSON(p.TotalDeposit),
		Metadata:     p.Metadata, Title: p.Title, Summary: p.Summary, Proposer: p.Proposer,
	}
	for _, msg := range p.Messages {
		rec.Messages = append(rec.Messages, AnyMsg{TypeURL: msg.TypeUrl, Value: msg.Value})
	}
	if t := p.FinalTallyResult; t != nil {
		rec.FinalTallyResult = &TallyResult{Yes: t.YesCount, Abstain: t.AbstainCount, No: t.NoCount, NoWithVeto: t.NoWithVetoCount}
	}
	for _, f := range []struct {
		dst *string
		t   *time.Time
	}{
		{&rec.SubmitTime, p.SubmitTime}, {&rec.DepositEndTime, p.DepositEndTime},
		{&rec.VotingStartTime, p.VotingStartTime}, {&rec.VotingEndTime, p.VotingEndTime},
	} {
		if *f.dst, err = optNanos(f.t); err != nil {
			return err
		}
	}
	total := sdk.Coins(p.TotalDeposit)
	if !total.IsValid() && !total.Empty() {
		return fmt.Errorf("invalid total deposit %s", total)
	}
	m.totalDep[id] = total
	m.maxID = max(m.maxID, id)
	m.totals.Proposals++
	return emit(m.out, MapKey("proposals", U64Key(id)), rec)
}

// queue checks one queue entry against its proposal and writes it as
// (end time in nanoseconds, id) -> empty object.
func (m *govMapper) queue(name string, rest, value []byte, want govv1.ProposalStatus, end func(*govv1.Proposal) *time.Time) error {
	if len(rest) < 9 {
		return fmt.Errorf("short queue key")
	}
	tbz, idbz := rest[:len(rest)-8], rest[len(rest)-8:]
	if !bytes.Equal(value, idbz) {
		return fmt.Errorf("queue value %x differs from key id %x", value, idbz)
	}
	t, err := sdk.ParseTimeBytes(tbz)
	if err != nil {
		return err
	}
	id := sdk.BigEndianToUint64(idbz)
	p, err := m.getProposal(id)
	if err != nil {
		return err
	}
	if p.Status != want || end(p) == nil || !end(p).Equal(t) {
		return fmt.Errorf("proposal %d in %s does not match its status or end time", id, name)
	}
	if _, err := nanos(t); err != nil {
		return err
	}
	return emit(m.out, MapKey(name, U64Key(uint64(t.UnixNano())), idbz), struct{}{})
}

func (m *govMapper) activeQueue(rest, value []byte) error {
	return m.queue("active_queue", rest, value, govv1.StatusVotingPeriod,
		func(p *govv1.Proposal) *time.Time { return p.VotingEndTime })
}

func (m *govMapper) inactiveQueue(rest, value []byte) error {
	return m.queue("inactive_queue", rest, value, govv1.StatusDepositPeriod,
		func(p *govv1.Proposal) *time.Time { return p.DepositEndTime })
}

func (m *govMapper) proposalID(_, value []byte) error {
	if len(value) != 8 {
		return fmt.Errorf("proposal id length %d", len(value))
	}
	m.nextID = sdk.BigEndianToUint64(value)
	return emit(m.out, ItemKey("next_proposal_id"), m.nextID)
}

func (m *govMapper) votingMarker(rest, value []byte) error {
	id, tail, err := be64(rest)
	if err != nil {
		return err
	}
	if err := noRest(tail); err != nil {
		return err
	}
	if !bytes.Equal(value, []byte{1}) {
		return fmt.Errorf("voting marker value %x", value)
	}
	p, err := m.getProposal(id)
	if err != nil {
		return err
	}
	if p.Status != govv1.StatusVotingPeriod {
		return fmt.Errorf("voting marker on proposal %d in status %s", id, p.Status)
	}
	return nil
}

func idAndAddr(rest []byte) (uint64, []byte, error) {
	id, tail, err := be64(rest)
	if err != nil {
		return 0, nil, err
	}
	addr, err := oneAddr(tail)
	return id, addr, err
}

func (m *govMapper) deposit(rest, value []byte) error {
	id, addr, err := idAndAddr(rest)
	if err != nil {
		return err
	}
	var d govv1.Deposit
	if err := d.Unmarshal(value); err != nil {
		return err
	}
	if d.ProposalId != id || d.Depositor != sdk.AccAddress(addr).String() {
		return fmt.Errorf("deposit fields differ from its key")
	}
	coins := sdk.Coins(d.Amount)
	if !coins.IsValid() {
		return fmt.Errorf("invalid deposit %s", coins)
	}
	if _, ok := m.totalDep[id]; !ok {
		return fmt.Errorf("deposit on missing proposal %d", id)
	}
	m.summed[id] = m.summed[id].Add(coins...)
	m.totals.Deposits = m.totals.Deposits.Add(coins...)
	return emit(m.out, MapKey("deposits", U64Key(id), accaddr(addr)), coinsJSON(coins))
}

var optionNames = map[govv1.VoteOption]string{
	govv1.OptionYes:        "yes",
	govv1.OptionAbstain:    "abstain",
	govv1.OptionNo:         "no",
	govv1.OptionNoWithVeto: "no_with_veto",
}

func (m *govMapper) vote(rest, value []byte) error {
	id, addr, err := idAndAddr(rest)
	if err != nil {
		return err
	}
	var v govv1.Vote
	if err := v.Unmarshal(value); err != nil {
		return err
	}
	if v.ProposalId != id || v.Voter != sdk.AccAddress(addr).String() {
		return fmt.Errorf("vote fields differ from its key")
	}
	if _, ok := m.totalDep[id]; !ok {
		return fmt.Errorf("vote on missing proposal %d", id)
	}
	rec := Vote{Metadata: v.Metadata, Options: []VoteOption{}}
	for _, o := range v.Options {
		name, ok := optionNames[o.Option]
		if !ok {
			return fmt.Errorf("unknown vote option %d", o.Option)
		}
		w, err := sdk.NewDecFromStr(o.Weight)
		if err != nil {
			return err
		}
		rec.Options = append(rec.Options, VoteOption{Option: name, Weight: decString(w)})
	}
	m.totals.Votes++
	return emit(m.out, MapKey("votes", U64Key(id), accaddr(addr)), rec)
}

func durNanos(d *time.Duration) string {
	if d == nil {
		return "0"
	}
	return fmt.Sprint(d.Nanoseconds())
}

func (m *govMapper) params(_, value []byte) error {
	var p govv1.Params
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	var decs [4]string
	for i, raw := range []string{p.Quorum, p.Threshold, p.VetoThreshold, p.MinInitialDepositRatio} {
		d, err := sdk.NewDecFromStr(raw)
		if err != nil {
			return err
		}
		decs[i] = decString(d)
	}
	return emit(m.out, ItemKey("params"), GovParams{
		MinDeposit:                 coinsJSON(p.MinDeposit),
		MaxDepositPeriodNanos:      durNanos(p.MaxDepositPeriod),
		VotingPeriodNanos:          durNanos(p.VotingPeriod),
		Quorum:                     decs[0],
		Threshold:                  decs[1],
		VetoThreshold:              decs[2],
		MinInitialDepositRatio:     decs[3],
		BurnVoteQuorum:             p.BurnVoteQuorum,
		BurnProposalDepositPrevote: p.BurnProposalDepositPrevote,
		BurnVoteVeto:               p.BurnVoteVeto,
	})
}
