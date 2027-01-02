package mapping

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"time"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	govv1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
)

// GovModuleAddr holds every deposit until it is refunded or burned. It is
// also the authority of every moved module (D7).
var GovModuleAddr = authtypes.NewModuleAddress(govtypes.ModuleName)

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
	open     map[uint64]bool      // in the deposit or voting period
	summed   map[uint64]sdk.Coins // sum of its stored deposits
	nextID   uint64
	maxID    uint64
	totals   GovTotals
}

// MapGov streams the x/gov store unchanged: x-gov imports the raw Go records
// (m13's ImportMsg::Records). It checks every record, the queues against
// proposal status and end times, and each proposal's stored deposits
// against its total deposit.
func MapGov(store storetypes.KVStore, out Sink) (GovTotals, error) {
	m := &govMapper{store: store, out: out, totalDep: map[uint64]sdk.Coins{}, open: map[uint64]bool{}, summed: map[uint64]sdk.Coins{}}
	m.totals.Deposits = sdk.Coins{}
	if err := walk("gov", store, m.prefixes()); err != nil {
		return GovTotals{}, err
	}
	// Go deletes a finished proposal's deposits; an open one keeps them all.
	for _, id := range slices.Sorted(maps.Keys(m.totalDep)) {
		sum, ok := m.summed[id]
		if !ok && !m.open[id] {
			continue
		}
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
		{Key: govtypes.ProposalsKeyPrefix, Name: "id", Action: Copy,
			Meaning: "proposal (gov v1 Proposal)", handle: m.proposal},
		{Key: govtypes.ActiveProposalQueuePrefix, Name: "time|id", Action: Copy,
			Meaning: "proposals in voting, by voting end time; value is the id", handle: m.activeQueue},
		{Key: govtypes.InactiveProposalQueuePrefix, Name: "time|id", Action: Copy,
			Meaning: "proposals collecting deposits, by deposit end time; value is the id", handle: m.inactiveQueue},
		{Key: govtypes.ProposalIDKey, Exact: true, Action: Copy,
			Meaning: "next proposal id (u64 big-endian)", handle: m.proposalID},
		{Key: govtypes.VotingPeriodProposalKeyPrefix, Name: "id", Action: Copy,
			Meaning: "marker for proposals in voting; must match the status", handle: m.votingMarker},
		{Key: govtypes.DepositsKeyPrefix, Name: "id|len|depositor", Action: Copy,
			Meaning: "deposit of one depositor (gov v1 Deposit)", handle: m.deposit},
		{Key: govtypes.VotesKeyPrefix, Name: "id|len|voter", Action: Copy,
			Meaning: "vote of one voter (gov v1 Vote)", handle: m.vote},
		{Key: govtypes.ParamsKey, Exact: true, Action: Copy,
			Meaning: "gov v1 Params", handle: m.params},
	}
}

func (m *govMapper) copyOf(prefix, rest, value []byte) error {
	return m.out(joinKey(prefix, rest), value)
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
	if p.Status < govv1.StatusDepositPeriod || p.Status > govv1.StatusFailed {
		return fmt.Errorf("unknown proposal status %d", p.Status)
	}
	total := sdk.Coins(p.TotalDeposit)
	if !total.IsValid() && !total.Empty() {
		return fmt.Errorf("invalid total deposit %s", total)
	}
	m.totalDep[id] = total
	m.open[id] = p.Status == govv1.StatusDepositPeriod || p.Status == govv1.StatusVotingPeriod
	m.maxID = max(m.maxID, id)
	m.totals.Proposals++
	return m.copyOf(govtypes.ProposalsKeyPrefix, rest, value)
}

// queue checks one queue entry against its proposal.
func (m *govMapper) queue(prefix, rest, value []byte, want govv1.ProposalStatus, end func(*govv1.Proposal) *time.Time) error {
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
		return fmt.Errorf("queued proposal %d does not match its status or end time", id)
	}
	return m.copyOf(prefix, rest, value)
}

func (m *govMapper) activeQueue(rest, value []byte) error {
	return m.queue(govtypes.ActiveProposalQueuePrefix, rest, value, govv1.StatusVotingPeriod,
		func(p *govv1.Proposal) *time.Time { return p.VotingEndTime })
}

func (m *govMapper) inactiveQueue(rest, value []byte) error {
	return m.queue(govtypes.InactiveProposalQueuePrefix, rest, value, govv1.StatusDepositPeriod,
		func(p *govv1.Proposal) *time.Time { return p.DepositEndTime })
}

func (m *govMapper) proposalID(rest, value []byte) error {
	if len(value) != 8 {
		return fmt.Errorf("proposal id length %d", len(value))
	}
	m.nextID = sdk.BigEndianToUint64(value)
	return m.copyOf(govtypes.ProposalIDKey, rest, value)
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
	return m.copyOf(govtypes.VotingPeriodProposalKeyPrefix, rest, value)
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
	return m.copyOf(govtypes.DepositsKeyPrefix, rest, value)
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
	if len(v.Options) == 0 {
		return fmt.Errorf("vote without options")
	}
	for _, o := range v.Options {
		if !govv1.ValidWeightedVoteOption(*o) {
			return fmt.Errorf("invalid vote option %s", o)
		}
	}
	m.totals.Votes++
	return m.copyOf(govtypes.VotesKeyPrefix, rest, value)
}

func (m *govMapper) params(rest, value []byte) error {
	var p govv1.Params
	if err := p.Unmarshal(value); err != nil {
		return err
	}
	return m.copyOf(govtypes.ParamsKey, rest, value)
}
