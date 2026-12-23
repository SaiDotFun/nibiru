// Command gen writes evidence, valid and not, with the answer of the Go
// evidence pool to each piece.
//
// Run it from the repository root:
//
//	go run ./node/crates/bft-evidence/testdata/gen > node/crates/bft-evidence/testdata/vectors
//
// The chain is the one in node/crates/bft/testdata/chain. Lines are
//
//	limits MAX_AGE_NUM_BLOCKS MAX_AGE_NANOSECONDS
//	NAME ACCEPTED EVIDENCE
//
// where EVIDENCE is a protobuf message in hex. The limits hold for the lines
// that follow.
package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/proto"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/merkle"
	"github.com/NibiruChain/nibiru/v2/bft/evidence"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/protoio"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	cmtstate "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/state"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const chainDir = "node/crates/bft/testdata/chain"

// chain is the recorded chain in the stores of a Go node.
type chain struct {
	states sm.Store
	blocks *store.BlockStore
	state  sm.State
	keys   map[string]ed25519.PrivKey // by address
}

// recordedApp answers with what the application returned in the recording.
type recordedApp struct {
	proxy.AppConnConsensus
	results *abci.ResponseFinalizeBlock
}

func (app *recordedApp) FinalizeBlock(context.Context, *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	return app.results, nil
}

func (app *recordedApp) Commit(context.Context) (*abci.ResponseCommit, error) {
	return &abci.ResponseCommit{}, nil
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func must[T any](value T, err error) T {
	check(err)
	return value
}

func loadChain() *chain {
	c := &chain{
		states: sm.NewStore(dbm.NewMemDB(), sm.StoreOptions{}),
		blocks: store.NewBlockStore(dbm.NewMemDB()),
		keys:   map[string]ed25519.PrivKey{},
	}
	for i := 0; i < 4; i++ {
		key := ed25519.GenPrivKeyFromSecret([]byte(fmt.Sprintf("nibiru-bft-test-%d", i)))
		c.keys[string(key.PubKey().Address())] = key
	}

	var genesis cmtstate.State
	check(proto.Unmarshal(must(os.ReadFile(filepath.Join(chainDir, "genesis_state"))), &genesis))
	c.state = *must(sm.FromProto(&genesis))
	app := &recordedApp{}
	executor := sm.NewBlockExecutor(c.states, cmtlog.NewNopLogger(), app,
		&mempool.NopMempool{}, sm.EmptyEvidencePool{}, c.blocks)

	file := bytes.NewReader(must(os.ReadFile(filepath.Join(chainDir, "blocks"))))
	reader := protoio.NewDelimitedReader(file, 1<<30)
	for file.Len() > 0 {
		var (
			blockPB  cmtproto.Block
			commitPB cmtproto.Commit
			results  abci.ResponseFinalizeBlock
		)
		for _, msg := range []proto.Message{&blockPB, &commitPB, &results} {
			_, err := reader.ReadMsg(msg)
			check(err)
		}
		block := must(types.BlockFromProto(&blockPB))
		if block.Height == 1 {
			// What InitChain changed.
			c.state.Version.Consensus = block.Version
			c.state.AppHash = block.AppHash
			c.state.LastResultsHash = merkle.HashFromByteSlices(nil)
			check(c.states.Save(c.state))
		}
		commit := must(types.CommitFromProto(&commitPB))
		parts := must(block.MakePartSet(types.BlockPartSizeBytes))
		c.blocks.SaveBlock(block, parts, commit)
		app.results = &results
		c.state = must(executor.ApplyBlock(c.state, commit.BlockID, block))
	}
	return c
}

func (c *chain) vals(height int64) *types.ValidatorSet {
	return must(c.states.LoadValidators(height))
}

func (c *chain) header(height int64) types.Header {
	return c.blocks.LoadBlockMeta(height).Header
}

func (c *chain) sign(vote *types.Vote) {
	key := c.keys[string(vote.ValidatorAddress)]
	vote.Signature = must(key.Sign(types.VoteSignBytes(c.state.ChainID, vote.ToProto())))
}

func blockID(b byte) types.BlockID {
	return types.BlockID{
		Hash:          bytes.Repeat([]byte{b}, 32),
		PartSetHeader: types.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{b + 1}, 32)},
	}
}

// duplicate is evidence that validator i voted for two blocks. The edit runs
// before the votes are signed.
func (c *chain) duplicate(height int64, i int32, kind cmtproto.SignedMsgType, edit func(a, b *types.Vote)) *types.DuplicateVoteEvidence {
	vals := c.vals(height)
	address, val := vals.GetByIndex(i)
	vote := func(id types.BlockID) *types.Vote {
		return &types.Vote{
			Type: kind, Height: height, Round: 1, BlockID: id,
			Timestamp:        c.header(height).Time.Add(time.Second),
			ValidatorAddress: address, ValidatorIndex: i,
		}
	}
	a, b := vote(blockID(1)), vote(blockID(7))
	if edit != nil {
		edit(a, b)
	}
	c.sign(a)
	c.sign(b)
	return &types.DuplicateVoteEvidence{
		VoteA: a, VoteB: b,
		TotalVotingPower: vals.TotalVotingPower(),
		ValidatorPower:   val.VotingPower,
		Timestamp:        c.header(height).Time,
	}
}

// attack is evidence of a conflicting block at a height, signed by all
// validators but the absent ones.
func (c *chain) attack(common, height int64, round int32, absent int, edit func(*types.Header)) *types.LightClientAttackEvidence {
	last := c.state.LastBlockHeight
	from := min(height, last-1)
	header := c.header(from)
	header.Height = height
	edit(&header)
	vals := c.vals(from)
	id := types.BlockID{Hash: header.Hash(), PartSetHeader: blockID(3).PartSetHeader}
	commit := &types.Commit{Height: height, Round: round, BlockID: id}
	for i, val := range vals.Validators {
		if i >= len(vals.Validators)-absent {
			commit.Signatures = append(commit.Signatures, types.NewCommitSigAbsent())
			continue
		}
		vote := &types.Vote{
			Type: cmtproto.PrecommitType, Height: height, Round: round, BlockID: id,
			Timestamp:        header.Time.Add(time.Second),
			ValidatorAddress: val.Address, ValidatorIndex: int32(i),
		}
		c.sign(vote)
		commit.Signatures = append(commit.Signatures, vote.CommitSig())
	}
	trusted := &types.SignedHeader{Commit: c.blocks.LoadBlockCommit(from)}
	ours := c.header(from)
	trusted.Header = &ours
	ev := &types.LightClientAttackEvidence{
		ConflictingBlock: &types.LightBlock{
			SignedHeader: &types.SignedHeader{Header: &header, Commit: commit},
			ValidatorSet: vals,
		},
		CommonHeight:     common,
		TotalVotingPower: c.vals(common).TotalVotingPower(),
		Timestamp:        c.header(common).Time,
	}
	for _, val := range ev.GetByzantineValidators(c.vals(common), trusted) {
		ev.ByzantineValidators = append(ev.ByzantineValidators, val.Copy())
	}
	return ev
}

// accepts asks a new pool, both as if a peer had sent the evidence and as if
// it were in a block.
func (c *chain) accepts(msg *cmtproto.Evidence) (bool, error) {
	var answers [2]error
	for i := range answers {
		pool := must(evidence.NewPool(dbm.NewMemDB(), c.states, c.blocks))
		ev, err := types.EvidenceFromProto(msg)
		if err == nil && i == 0 {
			err = pool.AddEvidence(ev)
		} else if err == nil {
			err = pool.CheckEvidence(types.EvidenceList{ev})
		}
		answers[i] = err
	}
	if (answers[0] == nil) != (answers[1] == nil) {
		log.Fatalf("the pool gave two answers: %v", answers)
	}
	return answers[0] == nil, answers[0]
}

func (c *chain) write(name string, want bool, ev types.Evidence) {
	var msg *cmtproto.Evidence
	// EvidenceToProto takes only evidence that is not empty.
	msg = must(types.EvidenceToProto(ev))
	// The pool must see what a peer would decode.
	bz := must(msg.Marshal())
	var decoded cmtproto.Evidence
	check(decoded.Unmarshal(bz))
	accepted, reason := c.accepts(&decoded)
	if accepted != want {
		log.Fatalf("%s: accepted %v: %v", name, accepted, reason)
	}
	fmt.Fprintf(os.Stderr, "%-34s %v\n", name, reason)
	fmt.Printf("%s %v %x\n", name, accepted, bz)
}

// limits changes the evidence parameters in the state that new pools load.
func (c *chain) limits(blocks int64, age time.Duration) {
	state := c.state.Copy()
	state.ConsensusParams.Evidence.MaxAgeNumBlocks = blocks
	state.ConsensusParams.Evidence.MaxAgeDuration = age
	check(c.states.Save(state))
	fmt.Printf("limits %d %d\n", blocks, age.Nanoseconds())
}

func main() {
	c := loadChain()
	const prevote, precommit = cmtproto.PrevoteType, cmtproto.PrecommitType

	c.limits(100_000, 48*time.Hour)
	c.write("votes_prevotes", true, c.duplicate(4, 0, prevote, nil))
	c.write("votes_precommits", true, c.duplicate(9, 2, precommit, nil))
	c.write("votes_first_height", true, c.duplicate(1, 1, prevote, nil))
	c.write("votes_last_height", true, c.duplicate(16, 0, prevote, nil))
	c.write("votes_one_for_nil", true, c.duplicate(5, 1, prevote, func(a, _ *types.Vote) {
		a.BlockID = types.BlockID{}
	}))
	c.write("votes_other_parts", true, c.duplicate(5, 1, prevote, func(a, b *types.Vote) {
		b.BlockID.Hash = a.BlockID.Hash
	}))
	c.write("votes_same_block", false, c.duplicate(5, 1, prevote, func(a, b *types.Vote) {
		b.BlockID = a.BlockID
	}))
	c.write("votes_other_round", false, c.duplicate(5, 1, prevote, func(a, _ *types.Vote) { a.Round = 2 }))
	c.write("votes_other_height", false, c.duplicate(5, 1, prevote, func(_, b *types.Vote) { b.Height = 6 }))
	c.write("votes_other_type", false, c.duplicate(5, 1, prevote, func(a, _ *types.Vote) { a.Type = precommit }))
	c.write("votes_two_validators", false, c.duplicate(5, 1, prevote, func(_, b *types.Vote) {
		b.ValidatorAddress, _ = c.vals(5).GetByIndex(2)
	}))
	votes := func(name string, edit func(*types.DuplicateVoteEvidence)) {
		ev := c.duplicate(5, 1, prevote, nil)
		edit(ev)
		c.write(name, false, ev)
	}
	votes("votes_wrong_order", func(ev *types.DuplicateVoteEvidence) { ev.VoteA, ev.VoteB = ev.VoteB, ev.VoteA })
	votes("votes_wrong_power", func(ev *types.DuplicateVoteEvidence) { ev.ValidatorPower++ })
	votes("votes_wrong_total", func(ev *types.DuplicateVoteEvidence) { ev.TotalVotingPower++ })
	votes("votes_wrong_time", func(ev *types.DuplicateVoteEvidence) { ev.Timestamp = ev.Timestamp.Add(1) })
	votes("votes_bad_signature_a", func(ev *types.DuplicateVoteEvidence) { ev.VoteA.Signature[3] ^= 1 })
	votes("votes_bad_signature_b", func(ev *types.DuplicateVoteEvidence) { ev.VoteB.Signature[3] ^= 1 })
	votes("votes_future_height", func(ev *types.DuplicateVoteEvidence) { ev.VoteA.Height, ev.VoteB.Height = 40, 40 })
	votes("votes_unknown_validator", func(ev *types.DuplicateVoteEvidence) {
		stranger := bytes.Repeat([]byte{9}, 20)
		ev.VoteA.ValidatorAddress, ev.VoteB.ValidatorAddress = stranger, stranger
	})

	otherApp := func(h *types.Header) { h.AppHash = bytes.Repeat([]byte{5}, 32) }
	otherData := func(h *types.Header) { h.DataHash = bytes.Repeat([]byte{5}, 32) }
	round := func(height int64) int32 { return c.blocks.LoadBlockCommit(height).Round }
	c.write("light_made_up_state", true, c.attack(3, 9, 0, 0, otherApp))
	c.write("light_made_up_state_one_absent", true, c.attack(3, 9, 0, 1, otherApp))
	c.write("light_two_blocks", true, c.attack(6, 6, round(6), 0, otherData))
	c.write("light_two_blocks_after_common", true, c.attack(4, 6, round(6), 0, otherData))
	c.write("light_two_rounds", false, c.attack(6, 6, round(6)+1, 0, otherData))
	c.write("light_made_up_at_common", false, c.attack(6, 6, round(6), 0, otherApp))
	c.write("light_too_few_signatures", false, c.attack(3, 9, 0, 2, otherApp))
	c.write("light_our_block", false, c.attack(6, 6, round(6), 0, func(*types.Header) {}))
	c.write("light_newer_than_ours", false, c.attack(3, 30, 0, 0, func(h *types.Header) {
		otherApp(h)
		h.Time = h.Time.Add(time.Hour)
	}))
	c.write("light_last_height", false, c.attack(3, 16, 0, 0, otherApp))
	light := func(name string, edit func(*types.LightClientAttackEvidence)) {
		ev := c.attack(3, 9, 0, 0, otherApp)
		edit(ev)
		c.write(name, false, ev)
	}
	light("light_wrong_total", func(ev *types.LightClientAttackEvidence) { ev.TotalVotingPower++ })
	light("light_wrong_time", func(ev *types.LightClientAttackEvidence) { ev.Timestamp = ev.Timestamp.Add(1) })
	light("light_wrong_common_height", func(ev *types.LightClientAttackEvidence) { ev.CommonHeight = 4 })
	light("light_one_not_named", func(ev *types.LightClientAttackEvidence) {
		ev.ByzantineValidators = ev.ByzantineValidators[1:]
	})
	light("light_nobody_named", func(ev *types.LightClientAttackEvidence) { ev.ByzantineValidators = nil })
	light("light_wrong_order", func(ev *types.LightClientAttackEvidence) {
		byz := ev.ByzantineValidators
		byz[0], byz[1] = byz[1], byz[0]
	})
	light("light_wrong_power", func(ev *types.LightClientAttackEvidence) { ev.ByzantineValidators[0].VotingPower++ })
	light("light_other_key", func(ev *types.LightClientAttackEvidence) {
		ev.ByzantineValidators[0].PubKey = ed25519.GenPrivKeyFromSecret([]byte("other")).PubKey()
	})
	light("light_bad_signature", func(ev *types.LightClientAttackEvidence) {
		ev.ConflictingBlock.Commit.Signatures[2].Signature[3] ^= 1
	})

	// Evidence is too old only when it is past both limits.
	c.limits(4, time.Nanosecond)
	c.write("votes_at_the_limit", true, c.duplicate(12, 0, prevote, nil))
	c.write("votes_past_the_limit", false, c.duplicate(11, 0, prevote, nil))
	c.write("light_past_the_limit", false, c.attack(3, 9, 0, 0, otherApp))
	c.limits(4, time.Hour)
	c.write("votes_old_blocks_only", true, c.duplicate(11, 0, prevote, nil))
}
