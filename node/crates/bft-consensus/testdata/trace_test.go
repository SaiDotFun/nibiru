// Records what bft/consensus does with random messages and timeouts, for
// src/trace_test.rs to replay. record.py compiles this file into
// package bft/consensus.
package consensus

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cstypes "github.com/NibiruChain/nibiru/v2/bft/consensus/types"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	cryptoenc "github.com/NibiruChain/nibiru/v2/bft/crypto/encoding"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtpubsub "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub"
	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

type traceApp struct{ *kvstore.Application }

func (traceApp) ExtendVote(
	context.Context, *abci.RequestExtendVote,
) (*abci.ResponseExtendVote, error) {
	return &abci.ResponseExtendVote{VoteExtension: []byte("ext")}, nil
}

func (traceApp) VerifyVoteExtension(
	_ context.Context, req *abci.RequestVerifyVoteExtension,
) (*abci.ResponseVerifyVoteExtension, error) {
	status := abci.ResponseVerifyVoteExtension_ACCEPT
	if string(req.VoteExtension) == "bad" {
		status = abci.ResponseVerifyVoteExtension_REJECT
	}
	return &abci.ResponseVerifyVoteExtension{Status: status}, nil
}

// Keeps the timer that timeoutTicker would run.
type traceTicker struct {
	t       *tracer
	last    timeoutInfo
	pending bool
}

func (*traceTicker) Start() error             { return nil }
func (*traceTicker) Stop() error              { return nil }
func (*traceTicker) Chan() <-chan timeoutInfo { return nil }
func (*traceTicker) SetLogger(log.Logger)     {}
func (k *traceTicker) ScheduleTimeout(ti timeoutInfo) {
	k.t.line("timer %d %d %d %d", ti.Height, ti.Round, ti.Step, ti.Duration.Nanoseconds())
	l := k.last
	if ti.Height < l.Height || (ti.Height == l.Height && (ti.Round < l.Round ||
		(ti.Round == l.Round && l.Step > 0 && ti.Step <= l.Step))) {
		return
	}
	k.last, k.pending = ti, true
}

type traceEvidence struct {
	sm.EmptyEvidencePool
	t *tracer
}

func (e traceEvidence) ReportConflictingVotes(a, b *types.Vote) {
	e.t.line("conflict %X %X", a.Signature, b.Signature)
}

type traceBlock struct {
	id    types.BlockID
	parts *types.PartSet
	valid bool
}

type tracer struct {
	test   *testing.T
	rng    *rand.Rand
	out    strings.Builder
	cs     *State
	ticker *traceTicker
	events types.Subscription
	pvs    []types.MockPV
	me     int
	height int64
	blocks []traceBlock
	focus  int // the block that others vote for, or nil if negative
	voted  map[string]bool
	base   time.Time // of other validators' votes; zero means the clock
	big    bool
	halted bool
	script bool           // play the situations below, too
	seen   map[string]int // how often what random messages reach rarely
}

func (t *tracer) line(format string, args ...any) {
	fmt.Fprintf(&t.out, format+"\n", args...)
}

type marshaler interface{ Marshal() ([]byte, error) }

func (t *tracer) hex(m marshaler) string {
	bz, err := m.Marshal()
	require.NoError(t.test, err)
	return hex.EncodeToString(bz)
}

func (t *tracer) chance(percent int) bool { return t.rng.Intn(100) < percent }

func (t *tracer) time() time.Time {
	if t.base.IsZero() {
		return time.Now().UTC()
	}
	t.base = t.base.Add(time.Millisecond)
	return t.base
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func blockName(b *types.Block, parts *types.PartSet) string {
	if b == nil {
		return "-"
	}
	h := parts.Header()
	return fmt.Sprintf("%x:%d:%x", []byte(b.Hash()), h.Total, []byte(h.Hash))
}

func (t *tracer) writeState() {
	s := t.cs.state
	vals, err := s.Validators.ToProto()
	require.NoError(t.test, err)
	lastVals, last := "-", "-"
	if s.LastBlockHeight > 0 {
		p, err := s.LastValidators.ToProto()
		require.NoError(t.test, err)
		lastVals = t.hex(p)
		last = orDash(hex.EncodeToString(t.cs.blockStore.LoadBlockMeta(s.LastBlockHeight).Header.AppHash))
	}
	t.line("state %d %d %s %s %s %s", s.InitialHeight, s.LastBlockHeight,
		orDash(hex.EncodeToString(s.AppHash)), last, t.hex(vals), lastVals)
}

// One input, everything it causes, and the state after it.
func (t *tracer) step(input string, handle func()) {
	if t.halted {
		return
	}
	t.line("in %d %s", time.Now().UnixNano(), input)
	defer func() {
		if r := recover(); r != nil {
			t.halted = true
			t.line("halt")
			t.test.Logf("halt: %.200v", r)
		}
	}()
	height := t.cs.Height
	before := t.cs.RoundState
	_, polka := before.Votes.Prevotes(before.Round).TwoThirdsMajority()
	defer func() { t.count(input, &before, polka) }()
	handle()
	for len(t.cs.statsMsgQueue) > 0 {
		<-t.cs.statsMsgQueue
	}
	require.NoError(t.test, t.cs.eventBus.Publish("Mark", types.EventDataString("mark")))
	for t.writeEvent(<-t.events.Out()) {
	}
	if t.cs.Height != height {
		t.writeState()
	}
	rs := t.cs.RoundState
	parts := "-"
	if rs.ProposalBlockParts != nil {
		h := rs.ProposalBlockParts.Header()
		parts = fmt.Sprintf("%d:%x:%d", h.Total, []byte(h.Hash), rs.ProposalBlockParts.Count())
	}
	t.line("rs %d %d %d %d %s %d %s %t %s %s %d %t", rs.Height, rs.Round, rs.Step,
		rs.LockedRound, blockName(rs.LockedBlock, rs.LockedBlockParts),
		rs.ValidRound, blockName(rs.ValidBlock, rs.ValidBlockParts),
		rs.Proposal != nil, blockName(rs.ProposalBlock, rs.ProposalBlockParts),
		parts, rs.CommitRound, rs.TriggeredTimeoutPrecommit)
	if rs.Height != t.height {
		t.height, t.blocks, t.focus = rs.Height, nil, 0
	}
	if rs.ProposalBlock != nil {
		t.know(rs.ProposalBlock, rs.ProposalBlockParts, true)
	}
}

func (t *tracer) count(input string, before *cstypes.RoundState, polka bool) {
	now := &t.cs.RoundState
	name := ""
	switch {
	case t.halted || now.Height != before.Height:
		return
	case polka && before.Step <= cstypes.RoundStepPropose && now.Step >= cstypes.RoundStepPrecommit:
		name = "late block"
	case strings.HasPrefix(input, "vote") && now.Round > before.Round:
		name = "round skip"
	case before.LockedBlock != nil && now.LockedBlock == nil:
		name = "unlock"
	case before.LockedBlock != nil && now.LockedRound > before.LockedRound:
		name = "new lock"
	case before.Proposal == nil && now.Proposal != nil && now.Proposal.POLRound >= 0:
		name = "valid block proposed again"
		if strings.HasPrefix(input, "proposal - ") {
			name = "own " + name
		}
	default:
		return
	}
	if t.cs.state.ConsensusParams.ABCI.VoteExtensionsEnabled(now.Height) {
		name += " with extensions"
	}
	t.seen[name]++
}

func (t *tracer) know(b *types.Block, parts *types.PartSet, valid bool) traceBlock {
	id := types.BlockID{Hash: b.Hash(), PartSetHeader: parts.Header()}
	for _, k := range t.blocks {
		if k.id.Equals(id) {
			return k
		}
	}
	t.blocks = append(t.blocks, traceBlock{id, parts, valid})
	return t.blocks[len(t.blocks)-1]
}

func (t *tracer) writeEvent(m cmtpubsub.Message) bool {
	switch e := m.Data().(type) {
	case types.EventDataString:
		return false
	case types.EventDataVote:
		t.line("event Vote %x", e.Vote.Signature)
	case types.EventDataNewRound:
		t.line("event NewRound %d %d %x", e.Height, e.Round, []byte(e.Proposer.Address))
	case types.EventDataCompleteProposal:
		t.line("event CompleteProposal %d %d %x", e.Height, e.Round, []byte(e.BlockID.Hash))
	case types.EventDataRoundState:
		t.line("event %s %d %d %s", m.Events()[types.EventTypeKey][0], e.Height, e.Round,
			strings.TrimPrefix(e.Step, "RoundStep"))
	case types.EventDataNewBlock:
		t.line("commit %x", []byte(e.BlockID.Hash))
	}
	return true
}

// An input, and then the messages this node sends itself.
func (t *tracer) input(input string, handle func()) {
	t.step(input, handle)
	t.drain()
}

func (t *tracer) drain() {
	for !t.halted && len(t.cs.internalMsgQueue) > 0 {
		t.message(<-t.cs.internalMsgQueue)
	}
}

func (t *tracer) message(mi msgInfo) {
	peer := orDash(string(mi.PeerID))
	var line string
	switch m := mi.Msg.(type) {
	case *ProposalMessage:
		line = fmt.Sprintf("proposal %s %s", peer, t.hex(m.Proposal.ToProto()))
	case *BlockPartMessage:
		p, err := m.Part.ToProto()
		require.NoError(t.test, err)
		line = fmt.Sprintf("part %s %d %d %s", peer, m.Height, m.Round, t.hex(p))
	case *VoteMessage:
		line = fmt.Sprintf("vote %s %s", peer, t.hex(m.Vote.ToProto()))
	}
	t.step(line, func() { t.cs.handleMsg(mi) })
}

func (t *tracer) send(m Message) {
	t.message(msgInfo{m, p2p.ID(fmt.Sprintf("peer%d", t.rng.Intn(3)))})
	t.drain()
}

func (t *tracer) garbage() types.BlockID {
	hash := func() []byte {
		bz := make([]byte, 32)
		t.rng.Read(bz)
		return bz
	}
	return types.BlockID{Hash: hash(), PartSetHeader: types.PartSetHeader{Total: 1, Hash: hash()}}
}

// Any validator but this node. Validator `liar` votes for invalid blocks too.
func (t *tracer) other() int {
	return (t.me + 1 + t.rng.Intn(len(t.pvs)-1)) % len(t.pvs)
}

func (t *tracer) vote(
	by int, vals *types.ValidatorSet, kind cmtproto.SignedMsgType, height int64, round int32,
	id types.BlockID,
) *types.Vote {
	address := t.pvs[by].PrivKey.PubKey().Address()
	index, val := vals.GetByAddress(address)
	if val == nil {
		return nil
	}
	v := &types.Vote{
		Type: kind, Height: height, Round: round, BlockID: id, Timestamp: t.time(),
		ValidatorAddress: address, ValidatorIndex: index,
	}
	extend := t.cs.state.ConsensusParams.ABCI.VoteExtensionsEnabled(height) &&
		kind == cmtproto.PrecommitType && !id.IsZero()
	if extend {
		v.Extension = []byte("ext")
		if t.chance(5) {
			v.Extension = []byte("bad")
		}
	}
	p := v.ToProto()
	require.NoError(t.test, t.pvs[by].SignVote(t.cs.state.ChainID, p))
	v.Signature = p.Signature
	if extend {
		v.ExtensionSignature = p.ExtensionSignature
	}
	return v
}

func (t *tracer) randomVote() {
	if t.chance(4) {
		t.focus = t.rng.Intn(100) - 25
	}
	var id types.BlockID
	by := t.other()
	kind := cmtproto.PrevoteType
	if (t.cs.Step >= cstypes.RoundStepPrecommit) != t.chance(15) {
		kind = cmtproto.PrecommitType
	}
	// Mostly those who have not voted yet.
	place := func() string { return fmt.Sprint(t.cs.Height, t.cs.Round, kind, by) }
	for i := 0; i < 5 && t.voted[place()] && !t.chance(10); i++ {
		by = t.other()
	}
	t.voted[place()] = true
	liar := by == (t.me+1)%len(t.pvs)
	if n := len(t.blocks); n > 0 && t.focus >= 0 && !t.chance(5) {
		b := t.blocks[t.focus%n]
		if liar && t.chance(20) {
			b = t.blocks[t.rng.Intn(n)]
		}
		if b.valid || liar {
			id = b.id
		}
	}
	if liar && t.chance(10) {
		id = t.garbage()
	}
	round := t.cs.Round
	switch r := t.rng.Intn(100); {
	case r < 5 && round > 0:
		round--
	case r < 12:
		round++
	case r < 14:
		round += 3
	}
	v := t.vote(by, t.cs.Validators, kind, t.cs.Height, round, id)
	if v == nil {
		return
	}
	if t.chance(3) {
		switch t.rng.Intn(4) {
		case 0:
			v.Signature = append([]byte{}, v.Signature...)
			v.Signature[0] ^= 1
		case 1:
			v.ValidatorIndex++
		case 2:
			v.Height++
		case 3:
			if kind == cmtproto.PrecommitType && !id.IsZero() {
				v.Extension = []byte("other")
				v.ExtensionSignature = v.Signature
			}
		}
	}
	t.send(&VoteMessage{v})
}

func (t *tracer) newBlock(proposer types.Address) traceBlock {
	cs := t.cs
	commit := &types.Commit{}
	if cs.Height > cs.state.InitialHeight {
		commit = cs.LastCommit.MakeExtendedCommit(cs.state.ConsensusParams.ABCI).ToCommit()
	}
	tx := []byte(fmt.Sprintf("key=%d", t.rng.Int63()))
	valid := true
	switch r := t.rng.Intn(100); {
	case t.big && r < 60:
		tx = append(tx, make([]byte, 50_000+t.rng.Intn(100_000))...)
	case r < 25:
		who, power := t.rng.Intn(len(t.pvs)), int64(8+t.rng.Intn(6))
		if who == t.me && len(t.pvs) > 3 && t.chance(50) {
			power = 0
		}
		pk, err := cryptoenc.PubKeyToProto(t.pvs[who].PrivKey.PubKey())
		require.NoError(t.test, err)
		tx = kvstore.MakeValSetChangeTx(pk, power)
	case r < 35:
		tx, valid = []byte("bad"), false
	}
	b, err := cs.state.MakeBlock(cs.Height, types.Txs{tx}, commit, nil, proposer)
	require.NoError(t.test, err)
	if t.chance(8) {
		b.AppHash, valid = []byte("wrong"), false
	}
	parts, err := b.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t.test, err)
	if int64(b.Size()) > cs.state.ConsensusParams.Block.MaxBytes {
		valid = false
	}
	return t.know(b, parts, valid)
}

func (t *tracer) randomProposal() {
	proposer := t.cs.Validators.GetProposer().Address
	for i, pv := range t.pvs {
		if i == t.me || string(pv.PrivKey.PubKey().Address()) != string(proposer) {
			continue
		}
		var b traceBlock
		pol := int32(-1)
		if n := len(t.blocks); n > 0 && t.chance(50) {
			b = t.blocks[t.rng.Intn(n)]
			if t.cs.Round > 0 && t.chance(70) {
				pol = t.rng.Int31n(t.cs.Round)
			}
		} else {
			b = t.newBlock(proposer)
		}
		if t.chance(3) {
			pol = t.cs.Round
		}
		p := types.NewProposal(t.cs.Height, t.cs.Round, pol, b.id)
		pb := p.ToProto()
		signer := pv
		if t.chance(4) {
			signer = t.pvs[t.other()]
		}
		require.NoError(t.test, signer.SignProposal(t.cs.state.ChainID, pb))
		p.Signature = pb.Signature
		t.send(&ProposalMessage{p})
		return
	}
}

func (t *tracer) randomPart() {
	if len(t.blocks) == 0 {
		return
	}
	b := t.blocks[t.rng.Intn(len(t.blocks))]
	if parts := t.cs.ProposalBlockParts; parts != nil && t.chance(70) {
		for _, k := range t.blocks {
			if k.id.PartSetHeader.Equals(parts.Header()) {
				b = k
			}
		}
	}
	part := b.parts.GetPart(t.rng.Intn(int(b.parts.Total())))
	if part == nil {
		return
	}
	height, round := t.cs.Height, t.cs.Round
	switch t.rng.Intn(30) {
	case 0:
		height--
	case 1:
		round++
	case 2:
		changed := *part
		changed.Bytes = append([]byte{}, part.Bytes...)
		changed.Bytes[0] ^= 1
		part = &changed
	}
	t.send(&BlockPartMessage{Height: height, Round: round, Part: part})
}

func (t *tracer) randomClaim() {
	id := types.BlockID{}
	if n := len(t.blocks); n > 0 && t.chance(80) {
		id = t.blocks[t.rng.Intn(n)].id
	}
	kind := cmtproto.PrevoteType
	if t.chance(50) {
		kind = cmtproto.PrecommitType
	}
	round := t.cs.Round
	if t.chance(10) {
		round += 2
	}
	peer := p2p.ID(fmt.Sprintf("peer%d", t.rng.Intn(3)))
	pb := id.ToProto()
	t.input(fmt.Sprintf("maj23 %s %d %d %d %s", peer, t.cs.Height, round, kind, orDash(t.hex(&pb))),
		func() { _ = t.cs.Votes.SetPeerMaj23(round, kind, peer, id) })
}

// Situations that random messages reach rarely. Each stops when the height
// ends, and random votes come in between.

func (t *tracer) at(height int64) bool {
	if t.chance(10) {
		t.randomVote()
	}
	return !t.halted && t.cs.Height == height
}

func (t *tracer) everyone(kind cmtproto.SignedMsgType, height int64, round int32, id types.BlockID) {
	for _, i := range t.rng.Perm(len(t.pvs)) {
		if i == t.me || !t.at(height) {
			continue
		}
		if v := t.vote(i, t.cs.Validators, kind, height, round, id); v != nil {
			t.send(&VoteMessage{v})
		}
	}
}

func (t *tracer) allParts(height int64, b traceBlock) {
	for _, i := range t.rng.Perm(int(b.parts.Total())) {
		if t.at(height) {
			t.send(&BlockPartMessage{Height: height, Round: t.cs.Round, Part: b.parts.GetPart(i)})
		}
	}
}

// Nothing if it is this node's turn.
func (t *tracer) propose(b traceBlock, pol int32) {
	proposer := t.cs.Validators.GetProposer().Address
	for i, pv := range t.pvs {
		if i == t.me || string(pv.PrivKey.PubKey().Address()) != string(proposer) {
			continue
		}
		p := types.NewProposal(t.cs.Height, t.cs.Round, pol, b.id)
		pb := p.ToProto()
		require.NoError(t.test, pv.SignProposal(t.cs.state.ChainID, pb))
		p.Signature = pb.Signature
		t.send(&ProposalMessage{p})
	}
}

func (t *tracer) validBlock() traceBlock {
	for {
		if b := t.newBlock(t.cs.Validators.GetProposer().Address); b.valid {
			return b
		}
	}
}

func (t *tracer) fire() {
	if ti := t.ticker.last; t.ticker.pending {
		t.ticker.pending = false
		rs := t.cs.RoundState
		t.input(fmt.Sprintf("timeout %d %d %d", ti.Height, ti.Round, ti.Step),
			func() { t.cs.handleTimeout(ti, rs) })
	}
}

// Lets timers run until the node is in a later round.
func (t *tracer) nextRound(height int64, round int32) {
	t.everyone(cmtproto.PrecommitType, height, round, types.BlockID{})
	for i := 0; i < 5 && t.cs.Round == round && t.at(height); i++ {
		t.fire()
	}
}

func (t *tracer) situation() {
	height := t.cs.Height
	for i := 0; i < 3 && t.cs.Step < cstypes.RoundStepPropose && t.at(height); i++ {
		t.fire()
	}
	if !t.at(height) {
		return
	}
	round := t.cs.Round
	switch t.rng.Intn(4) {
	case 0: // +2/3 prevotes, and only then the proposal, the block or both
		b := t.validBlock()
		early := t.chance(50)
		if early {
			t.propose(b, -1)
		}
		id := b.id
		if t.chance(20) {
			id = types.BlockID{}
		}
		t.everyone(cmtproto.PrevoteType, height, round, id)
		if !early && t.at(height) {
			t.propose(b, -1)
		}
		t.allParts(height, b)
	case 1: // votes from a later round
		var id types.BlockID
		if t.chance(50) {
			id = t.validBlock().id
		}
		kind := cmtproto.PrevoteType
		if t.chance(50) {
			kind = cmtproto.PrecommitType
		}
		t.everyone(kind, height, round+1+t.rng.Int31n(3), id)
	default: // a lock, and then the same or another block in later rounds
		if t.cs.ProposalBlock == nil {
			b := t.validBlock()
			t.propose(b, -1)
			t.allParts(height, b)
		}
		if !t.at(height) || t.cs.ProposalBlock == nil {
			return
		}
		first := t.know(t.cs.ProposalBlock, t.cs.ProposalBlockParts, true)
		t.everyone(cmtproto.PrevoteType, height, round, first.id)
		if t.at(height) {
			t.nextRound(height, round)
		}
		for i := 0; i < 4 && t.at(height) && t.cs.Round > round; i++ {
			now := t.cs.Round
			next := first
			switch t.rng.Intn(4) {
			case 0:
				next = t.validBlock()
				t.propose(next, -1)
			case 1:
				next = traceBlock{}
			default:
				t.propose(first, round)
			}
			if next.parts != nil && t.chance(70) {
				t.allParts(height, next)
			}
			if t.chance(30) && t.at(height) {
				t.fire()
			}
			if t.chance(70) && t.at(height) {
				t.everyone(cmtproto.PrevoteType, height, now, next.id)
			}
			if t.at(height) && t.cs.Round == now {
				t.nextRound(height, now)
			}
		}
	}
}

func (t *tracer) act() {
	alone := len(t.pvs) == 1
	if t.script && t.chance(5) {
		t.situation()
		return
	}
	switch r := t.rng.Intn(100); {
	case r < 8 || (alone && r < 80):
		t.fire()
	case r >= 96:
		t.input("txs", t.cs.handleTxsAvailable)
	case alone:
	case r < 62:
		t.randomVote()
	case r < 72:
		t.randomProposal()
	case r < 89:
		t.randomPart()
	case r < 92:
		t.randomClaim()
	default:
		if t.cs.LastCommit == nil {
			return
		}
		id, _ := t.cs.LastCommit.TwoThirdsMajority()
		v := t.vote(t.other(), t.cs.LastValidators, cmtproto.PrecommitType, t.cs.Height-1,
			t.cs.LastCommit.GetRound(), id)
		if v != nil {
			t.send(&VoteMessage{v})
		}
	}
}

func recordTrace(test_ *testing.T, seed int64, steps int, seen map[string]int) (string, int64) {
	rng := rand.New(rand.NewSource(seed))
	t := &tracer{test: test_, rng: rng, big: seed%8 == 7, voted: map[string]bool{}, seen: seen}
	n := []int{4, 4, 5, 7, 4, 1, 3, 4}[seed%8]
	if n == 1 {
		steps /= 5 // it commits with almost every timeout
	}
	t.script = n >= 4 && seed/8%2 == 1
	for i := 0; i < n; i++ {
		key := ed25519.GenPrivKeyFromSecret([]byte(fmt.Sprintf("%d/%d", seed, i)))
		t.pvs = append(t.pvs, types.NewMockPVWithParams(key, false, false))
	}
	t.me = rng.Intn(n)

	params := types.DefaultConsensusParams()
	params.ABCI.VoteExtensionsEnableHeight = []int64{0, 0, 1, 2}[rng.Intn(4)]
	if t.big {
		params.Block.MaxBytes = 120_000
		params.Evidence.MaxBytes = 10_000
	}
	genesis := time.Now().UTC()
	if rng.Intn(2) == 0 {
		genesis = genesis.Add(time.Hour)
		t.base = genesis
	}
	doc := &types.GenesisDoc{
		GenesisTime: genesis, InitialHeight: 1, ChainID: test.DefaultTestChainID, ConsensusParams: params,
	}
	for _, pv := range t.pvs {
		doc.Validators = append(doc.Validators,
			types.GenesisValidator{PubKey: pv.PrivKey.PubKey(), Power: int64(8 + rng.Intn(6))})
	}
	state, err := sm.MakeGenesisState(doc)
	require.NoError(test_, err)

	conf := test.ResetTestRoot("consensus_trace")
	defer os.RemoveAll(conf.RootDir)
	// Without the wait, one validator would make blocks forever.
	conf.Consensus.SkipTimeoutCommit = rng.Intn(2) == 0 && n > 1
	conf.Consensus.CreateEmptyBlocks = rng.Intn(3) > 0
	if rng.Intn(4) == 0 {
		conf.Consensus.CreateEmptyBlocksInterval = 7 * time.Millisecond
	}
	cs := newStateWithConfig(conf, state, t.pvs[t.me], traceApp{kvstore.NewInMemoryApplication()})
	cs.SetLogger(log.NewNopLogger())
	defer func() { _ = cs.eventBus.Stop() }()
	t.cs, t.height = cs, cs.Height
	t.ticker = &traceTicker{t: t}
	cs.timeoutTicker = t.ticker
	cs.evpool = traceEvidence{t: t}
	t.events, err = cs.eventBus.Subscribe(context.Background(), "trace", cmtquery.All, 10_000)
	require.NoError(test_, err)

	c := conf.Consensus
	t.line("config %x %t %t %d %d %d",
		[]byte(t.pvs[t.me].PrivKey.PubKey().Address()), c.SkipTimeoutCommit, c.CreateEmptyBlocks,
		c.CreateEmptyBlocksInterval.Nanoseconds(), params.ABCI.VoteExtensionsEnableHeight,
		params.Block.MaxBytes)
	t.writeState()
	t.input("start", func() { cs.scheduleRound0(cs.GetRoundState()) })
	for i := 0; i < steps && !t.halted; i++ {
		t.act()
	}
	return t.out.String(), cs.Height
}

func TestRecordTraces(t *testing.T) {
	dir := os.Getenv("TRACE_DIR")
	if dir == "" {
		t.Skip("TRACE_DIR is not set")
	}
	number := func(name string) int {
		n, err := strconv.Atoi(os.Getenv(name))
		require.NoError(t, err, name)
		return n
	}
	first, count, steps := number("TRACE_FIRST"), number("TRACE_COUNT"), number("TRACE_STEPS")
	heights, seen := int64(0), map[string]int{}
	for seed := first; seed < first+count; seed++ {
		trace, height := recordTrace(t, int64(seed), steps, seen)
		heights += height - 1
		path := filepath.Join(dir, fmt.Sprintf("%d.trace", seed))
		require.NoError(t, os.WriteFile(path, []byte(trace), 0o644))
	}
	t.Logf("%d traces, %d blocks, %v", count, heights, seen)
}
