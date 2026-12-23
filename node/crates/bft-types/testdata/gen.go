//go:build ignore

// Writes vectors.json, which the Rust tests compare with bft-types. From the
// repository root:
//
//	go run node/crates/bft-types/testdata/gen.go > node/crates/bft-types/testdata/vectors.json
//
// A larger -n makes more cases for a local run; see src/vectors_test.rs.
package main

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"math"
	"math/rand"
	"os"
	"time"

	"github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/proto"
	"google.golang.org/protobuf/encoding/protowire"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/merkle"
	"github.com/NibiruChain/nibiru/v2/bft/libs/bits"
	cmtmath "github.com/NibiruChain/nibiru/v2/bft/libs/math"
	pcrypto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/crypto"
	pstate "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/state"
	pb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	pversion "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/version"
	"github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

type obj = map[string]any

var r = rand.New(rand.NewSource(1))

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func enc(m proto.Message) string {
	bz, err := proto.Marshal(m)
	check(err)
	return hex.EncodeToString(bz)
}

func raw(n int) []byte {
	bz := make([]byte, n)
	r.Read(bz)
	return bz
}

// Half the timestamps have no nanoseconds, which protobuf leaves out.
func when() time.Time {
	return time.Unix(1_700_000_000+r.Int63n(1e8), r.Int63n(2)*r.Int63n(1e9)).UTC()
}

func blockID() types.BlockID {
	return types.BlockID{
		Hash:          raw(32),
		PartSetHeader: types.PartSetHeader{Total: 1 + uint32(r.Intn(1600)), Hash: raw(32)},
	}
}

func powers(n int) []int64 {
	out := make([]int64, n)
	for i := range out {
		switch r.Intn(4) {
		case 0:
			out[i] = 10 // ties
		case 1:
			out[i] = 1 + r.Int63n(1e12)
		default:
			out[i] = 1 + r.Int63n(1000)
		}
	}
	return out
}

func validators(n int) ([]*types.Validator, map[string]ed25519.PrivKey) {
	vals, keys := make([]*types.Validator, n), map[string]ed25519.PrivKey{}
	for i, power := range powers(n) {
		key := ed25519.GenPrivKeyFromSecret(raw(32))
		vals[i] = types.NewValidator(key.PubKey(), power)
		keys[string(vals[i].Address)] = key
	}
	return vals, keys
}

func sign(key ed25519.PrivKey, msg []byte) []byte {
	sig, err := key.Sign(msg)
	check(err)
	return sig
}

// Signs a commit for id. One in `skip` signatures is absent, one is for nil.
func commit(chain string, height int64, id types.BlockID, set *types.ValidatorSet,
	keys map[string]ed25519.PrivKey, skip int) *types.Commit {
	c := &types.Commit{Height: height, Round: int32(r.Intn(3)), BlockID: id}
	for _, val := range set.Validators {
		sig := types.CommitSig{
			BlockIDFlag: types.BlockIDFlagCommit, ValidatorAddress: val.Address, Timestamp: when(),
		}
		switch r.Intn(skip) {
		case 0:
			sig = types.NewCommitSigAbsent()
		case 1:
			sig.BlockIDFlag = types.BlockIDFlagNil
		}
		c.Signatures = append(c.Signatures, sig)
	}
	for i, val := range set.Validators {
		if sig := &c.Signatures[i]; sig.BlockIDFlag != types.BlockIDFlagAbsent {
			sig.Signature = sign(keys[string(val.Address)], c.VoteSignBytes(chain, int32(i)))
		}
	}
	return c
}

func vote() *types.Vote {
	v := &types.Vote{
		Type: pb.SignedMsgType(1 + r.Intn(2)), Height: 1 + r.Int63n(1e9), Round: int32(r.Intn(3)),
		Timestamp: when(), ValidatorAddress: raw(20), ValidatorIndex: int32(r.Intn(200)),
		Signature: raw(64),
	}
	if r.Intn(3) > 0 {
		v.BlockID = blockID()
		if v.Type == pb.PrecommitType {
			v.Extension, v.ExtensionSignature = raw(r.Intn(40)), raw(64)
		}
	}
	return v
}

func header(chain string, height int64, set *types.ValidatorSet) types.Header {
	return types.Header{
		Version: pversion.Consensus{Block: 11, App: uint64(r.Intn(3))},
		ChainID: chain, Height: height, Time: when(), LastBlockID: blockID(),
		LastCommitHash: raw(32), DataHash: raw(32), ValidatorsHash: set.Hash(),
		NextValidatorsHash: raw(32), ConsensusHash: raw(32), AppHash: raw(r.Intn(40)),
		LastResultsHash: raw(32), EvidenceHash: raw(32), ProposerAddress: raw(20),
	}
}

func lightBlock(chain string) *types.LightBlock {
	vals, keys := validators(1 + r.Intn(4))
	set := types.NewValidatorSet(vals)
	h := header(chain, 1+r.Int63n(1e9), set)
	id := blockID()
	id.Hash = h.Hash()
	return &types.LightBlock{
		SignedHeader: &types.SignedHeader{Header: &h, Commit: commit(chain, h.Height, id, set, keys, 9)},
		ValidatorSet: set,
	}
}

func duplicateVote() types.Evidence {
	vals, _ := validators(3)
	a, b := vote(), vote()
	a.ValidatorAddress, b.ValidatorAddress = vals[1].Address, vals[1].Address
	a.BlockID, b.BlockID = blockID(), blockID()
	ev, err := types.NewDuplicateVoteEvidence(a, b, when(), types.NewValidatorSet(vals))
	check(err)
	return ev
}

func lightAttack() types.Evidence {
	block := lightBlock("attack-1")
	return &types.LightClientAttackEvidence{
		ConflictingBlock: block, CommonHeight: 1 + r.Int63n(block.Height),
		ByzantineValidators: block.ValidatorSet.Validators[:1],
		TotalVotingPower:    1 + r.Int63n(1000), Timestamp: when(),
	}
}

func evidence() types.Evidence {
	if r.Intn(2) == 0 {
		return duplicateVote()
	}
	return lightAttack()
}

func txs() []types.Tx {
	out := make([]types.Tx, r.Intn(6))
	for i := range out {
		out[i] = raw(r.Intn(80))
	}
	return out
}

func params() types.ConsensusParams {
	p := *types.DefaultConsensusParams()
	p.Block.MaxBytes, p.Block.MaxGas = 1+r.Int63n(1e8), r.Int63n(1e9)-1
	p.Evidence.MaxAgeDuration = time.Duration(1 + r.Int63n(1e17))
	p.Version.App, p.ABCI.VoteExtensionsEnableHeight = uint64(r.Intn(3)), r.Int63n(100)
	return p
}

// A state after `height` blocks, and the keys of its validators.
func stateAt(height int64) (state.State, map[string]ed25519.PrivKey) {
	vals, keys := validators(1 + r.Intn(5))
	set := types.NewValidatorSet(vals)
	s := state.State{
		Version: state.InitStateVersion, ChainID: "state-1", InitialHeight: 1,
		LastBlockHeight: height, LastBlockTime: when(), LastValidators: types.NewValidatorSet(nil),
		Validators: set, NextValidators: set.CopyIncrementProposerPriority(1),
		LastHeightValidatorsChanged: 1, ConsensusParams: params(),
		LastHeightConsensusParamsChanged: 1, AppHash: raw(32),
	}
	if height > 0 {
		s.LastBlockID, s.LastValidators, s.LastResultsHash = blockID(), set.Copy(), raw(32)
	}
	if r.Intn(2) == 0 {
		s.NextBlockCommitWait = &abci.CommitWait{Milliseconds: uint64(r.Intn(30001))}
	}
	return s, keys
}

func block() (state.State, *types.Block) {
	height := r.Int63n(3)
	s, keys := stateAt(height)
	last := &types.Commit{}
	if height > 0 {
		last = commit(s.ChainID, height, s.LastBlockID, s.LastValidators, keys, 6)
	}
	var evs []types.Evidence
	for i := r.Intn(3); i > 0; i-- {
		evs = append(evs, evidence())
	}
	b, err := s.MakeBlock(height+1, txs(), last, evs, s.Validators.GetProposer().Address)
	check(err)
	return s, b
}

func merkleCase(size int) obj {
	items, hexItems, proofs := make([][]byte, size), []string{}, []string{}
	for i := range items {
		items[i] = raw(r.Intn(40))
		hexItems = append(hexItems, hex.EncodeToString(items[i]))
	}
	root, ps := merkle.ProofsFromByteSlices(items)
	for _, p := range ps {
		proofs = append(proofs, enc(p.ToProto()))
	}
	return obj{"items": hexItems, "root": hex.EncodeToString(root), "proofs": proofs}
}

func voteCase() obj {
	v := vote()
	return obj{
		"pb": enc(v.ToProto()), "chain_id": "vote-1",
		"sign_bytes":           hex.EncodeToString(types.VoteSignBytes("vote-1", v.ToProto())),
		"extension_sign_bytes": hex.EncodeToString(types.VoteExtensionSignBytes("vote-1", v.ToProto())),
	}
}

func proposal() *types.Proposal {
	p := types.NewProposal(1+r.Int63n(1e9), int32(r.Intn(3)), int32(r.Intn(3))-1, blockID())
	p.Timestamp, p.Signature = when(), raw(64)
	return p
}

func proposalCase() obj {
	p := proposal()
	return obj{
		"pb": enc(p.ToProto()), "chain_id": "vote-1",
		"sign_bytes": hex.EncodeToString(types.ProposalSignBytes("vote-1", p.ToProto())),
	}
}

func blockCase(big bool) obj {
	s, b := block()
	if big {
		data := make([]byte, 2*types.BlockPartSizeBytes)
		for i := range data {
			data[i] = byte(i)
		}
		// Rust repeats this transaction, so the file stays small.
		s.ConsensusParams = params()
		var err error
		b, err = s.MakeBlock(b.Height, []types.Tx{data}, b.LastCommit, nil, b.ProposerAddress)
		check(err)
	}
	parts, err := b.MakePartSet(types.BlockPartSizeBytes)
	check(err)
	psh := parts.Header()
	sp, err := s.ToProto()
	check(err)
	out := obj{
		"state": enc(sp), "last_commit": enc(b.LastCommit.ToProto()), "height": b.Height,
		"proposer": hex.EncodeToString(b.ProposerAddress), "hash": hex.EncodeToString(b.Hash()),
		"part_set_header": enc(proto.Message(ptr(psh.ToProto()))), "big": big,
		"meta": enc(types.NewBlockMeta(b, parts).ToProto()),
	}
	if !big {
		bp, err := b.ToProto()
		check(err)
		out["pb"] = enc(bp)
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func evidenceCase(ev types.Evidence) obj {
	p, err := types.EvidenceToProto(ev)
	check(err)
	misbehavior := []string{}
	for _, m := range ev.ABCI() {
		misbehavior = append(misbehavior, enc(&m))
	}
	data := types.EvidenceData{Evidence: types.EvidenceList{ev, ev}}
	return obj{
		"pb": enc(p), "hash": hex.EncodeToString(ev.Hash()), "abci": misbehavior,
		"list_hash": hex.EncodeToString(data.Hash()), "list_size": data.ByteSize(),
	}
}

func snapshot(s *types.ValidatorSet) obj {
	p, err := s.ToProto()
	check(err)
	return obj{
		"pb": enc(p), "hash": hex.EncodeToString(s.Hash()),
		"priority_hash": hex.EncodeToString(s.ProposerPriorityHash()),
	}
}

func encodeVals(vals []*types.Validator) []string {
	out := []string{}
	for _, v := range vals {
		p, err := v.ToProto()
		check(err)
		out = append(out, enc(p))
	}
	return out
}

// Applies random rotations, updates and copies to one set.
func setCase(wild bool) obj {
	vals, _ := validators(1 + r.Intn(6))
	set := types.NewValidatorSet(vals)
	out := obj{"validators": encodeVals(vals)}
	if wild {
		// Any priorities, and power near the limit.
		for _, v := range set.Validators {
			v.ProposerPriority = int64(r.Uint64())
		}
		set.Validators[0].VotingPower = types.MaxTotalVotingPower / 2
		p, err := set.ToProto()
		check(err)
		out = obj{"pb": enc(p)}
		set, err = types.ValidatorSetFromProto(p)
		check(err)
	}
	steps := []obj{{"op": "start", "after": snapshot(set)}}
	for i := 0; i < 8; i++ {
		step := obj{}
		switch r.Intn(4) {
		case 0:
			step["op"] = "copy"
			set = set.Copy()
		case 1:
			times := 1 + r.Intn(5)
			step["op"], step["times"] = "increment", times
			set.IncrementProposerPriority(int32(times))
		default:
			changes, _ := validators(r.Intn(3))
			if wild && len(changes) > 0 && r.Intn(2) == 0 {
				changes[0].VotingPower = types.MaxTotalVotingPower/2 + r.Int63n(3) - 1
			}
			for _, v := range set.Validators {
				if r.Intn(3) == 0 {
					c := v.Copy()
					c.VotingPower = powers(1)[0] * int64(r.Intn(3))
					changes = append(changes, c)
				}
			}
			if len(changes) > 0 && r.Intn(8) == 0 {
				changes = append(changes, changes[0].Copy())
			}
			step["op"], step["changes"] = "update", encodeVals(changes)
			step["ok"] = set.UpdateWithChangeSet(changes) == nil
		}
		step["after"] = snapshot(set)
		steps = append(steps, step)
	}
	out["steps"] = steps
	return out
}

func kind(err error) string {
	if err == nil {
		return "ok"
	}
	if types.IsErrNotEnoughVotingPowerSigned(err) {
		return "power"
	}
	return "invalid"
}

func verifyCase() obj {
	const chain = "verify-1"
	vals, keys := validators(1 + r.Intn(6))
	set, id := types.NewValidatorSet(vals), blockID()
	c := commit(chain, 7, id, set, keys, 3+r.Intn(12))
	sig := &c.Signatures[r.Intn(len(c.Signatures))]
	if sig.BlockIDFlag != types.BlockIDFlagAbsent {
		switch r.Intn(6) {
		case 0:
			sig.Signature = append([]byte{}, sig.Signature...)
			sig.Signature[r.Intn(64)] ^= 1
		case 1:
			sig.Signature = sig.Signature[:63]
		case 2:
			sig.ValidatorAddress = set.Validators[0].Address
		}
	}
	trusted := set
	if r.Intn(2) == 0 { // a set that overlaps with the signers
		other, _ := validators(2)
		trusted = types.NewValidatorSet(append(other, vals[:1+r.Intn(len(vals))]...))
	}
	sp, err := set.ToProto()
	check(err)
	tp, err := trusted.ToProto()
	check(err)
	level := cmtmath.Fraction{Numerator: uint64(1 + r.Intn(3)), Denominator: 3}
	if r.Intn(10) == 0 {
		level.Numerator = math.MaxInt64
	}
	median, medianErr := state.MedianTime(c, trusted)
	legacy, _ := state.MedianTimeLegacy(c, trusted)
	out := obj{
		"validators": enc(sp), "trusted": enc(tp), "commit": enc(c.ToProto()),
		"commit_hash": hex.EncodeToString(c.Hash()), "chain_id": chain,
		"numerator": level.Numerator, "denominator": level.Denominator,
		"verify":          kind(set.VerifyCommit(chain, id, 7, c)),
		"light":           kind(set.VerifyCommitLight(chain, id, 7, c)),
		"light_all":       kind(set.VerifyCommitLightAllSignatures(chain, id, 7, c)),
		"trusting":        kind(trusted.VerifyCommitLightTrusting(chain, c, level)),
		"trusting_all":    kind(trusted.VerifyCommitLightTrustingAllSignatures(chain, c, level)),
		"wrong_height":    kind(set.VerifyCommit(chain, id, 8, c)),
		"unknown_signers": medianErr != nil,
	}
	if medianErr == nil {
		out["median"] = []int64{median.Unix(), int64(median.Nanosecond())}
		out["median_legacy"] = []int64{legacy.Unix(), int64(legacy.Nanosecond())}
	}
	return out
}

// Follows one set through many heights, as the engine does: it applies the
// application's changes, rotates once, and rotates more for later rounds.
func rotationCase(heights int) obj {
	vals, _ := validators(1 + r.Intn(8))
	set := types.NewValidatorSet(vals)
	out := obj{"validators": encodeVals(vals)}
	blocks := []obj{}
	for i := 0; i < heights; i++ {
		b := obj{}
		if r.Intn(3) == 0 {
			changes, _ := validators(r.Intn(2)) // joins
			for _, v := range set.Validators {
				if r.Intn(4) == 0 { // leaves, or changes its power
					c := v.Copy()
					c.VotingPower = powers(1)[0] * int64(r.Intn(3))
					changes = append(changes, c)
				}
			}
			b["changes"], b["ok"] = encodeVals(changes), set.UpdateWithChangeSet(changes) == nil
		}
		set = set.CopyIncrementProposerPriority(1)
		rounds := []string{}
		for round := int32(0); round < 4; round++ {
			at := set
			if round > 0 {
				at = set.CopyIncrementProposerPriority(round)
			}
			rounds = append(rounds, hex.EncodeToString(at.GetProposer().Address))
		}
		b["proposers"] = rounds
		b["priority_hash"] = hex.EncodeToString(set.ProposerPriorityHash())
		b["hash"] = hex.EncodeToString(set.Hash())
		blocks = append(blocks, b)
	}
	out["blocks"] = blocks
	return out
}

// Commits that each have one fault. Four validators have equal power unless
// `powers` says otherwise, and all of them sign unless `flags` says otherwise.
func failureCases() []obj {
	const chain, height = "verify-1", int64(7)
	const yes, null, none = types.BlockIDFlagCommit, types.BlockIDFlagNil, types.BlockIDFlagAbsent
	type args struct {
		chain  string
		height int64
		id     types.BlockID
		c      *types.ExtendedCommit
	}
	flip := func(bz []byte) []byte {
		bz = append([]byte{}, bz...)
		bz[5] ^= 1
		return bz
	}
	cases := []struct {
		name   string
		powers []int64
		flags  []types.BlockIDFlag
		edit   func(a *args)
	}{
		{name: "valid"},
		{name: "one absent", flags: []types.BlockIDFlag{yes, yes, yes, none}},
		{name: "one for nil", flags: []types.BlockIDFlag{yes, yes, yes, null}},
		{name: "half absent", flags: []types.BlockIDFlag{yes, yes, none, none}},
		{name: "half for nil", flags: []types.BlockIDFlag{yes, yes, null, null}},
		{name: "all for nil", flags: []types.BlockIDFlag{null, null, null, null}},
		{name: "all absent", flags: []types.BlockIDFlag{none, none, none, none}},
		{name: "exactly two thirds", powers: []int64{10, 10, 10}, flags: []types.BlockIDFlag{yes, yes, none}},
		{name: "one more than two thirds", powers: []int64{11, 10, 10}, flags: []types.BlockIDFlag{yes, yes, none}},
		{name: "wrong chain", edit: func(a *args) { a.chain = "verify-2" }},
		{name: "wrong height", edit: func(a *args) { a.height++ }},
		{name: "wrong block", edit: func(a *args) { a.id.Hash = flip(a.id.Hash) }},
		{name: "wrong part set", edit: func(a *args) { a.id.PartSetHeader.Total++ }},
		{name: "commit says another height", edit: func(a *args) { a.c.Height++; a.height++ }},
		{name: "commit says another round", edit: func(a *args) { a.c.Round++ }},
		{name: "signature missing", edit: func(a *args) { a.c.ExtendedSignatures = a.c.ExtendedSignatures[:3] }},
		{name: "signature too many", edit: func(a *args) {
			a.c.ExtendedSignatures = append(a.c.ExtendedSignatures, a.c.ExtendedSignatures[0])
		}},
		{name: "first signature wrong", edit: func(a *args) {
			a.c.ExtendedSignatures[0].Signature = flip(a.c.ExtendedSignatures[0].Signature)
		}},
		{name: "last signature wrong", edit: func(a *args) {
			a.c.ExtendedSignatures[3].Signature = flip(a.c.ExtendedSignatures[3].Signature)
		}},
		{name: "nil signature wrong", flags: []types.BlockIDFlag{yes, yes, yes, null}, edit: func(a *args) {
			a.c.ExtendedSignatures[3].Signature = flip(a.c.ExtendedSignatures[3].Signature)
		}},
		{name: "wrong signature and too little power", flags: []types.BlockIDFlag{yes, yes, none, none}, edit: func(a *args) {
			a.c.ExtendedSignatures[0].Signature = flip(a.c.ExtendedSignatures[0].Signature)
		}},
		{name: "short signature and too little power", flags: []types.BlockIDFlag{yes, yes, none, none}, edit: func(a *args) {
			a.c.ExtendedSignatures[0].Signature = a.c.ExtendedSignatures[0].Signature[:63]
		}},
		{name: "long signature", edit: func(a *args) {
			a.c.ExtendedSignatures[1].Signature = append(flip(a.c.ExtendedSignatures[1].Signature), 0)
		}},
		{name: "wrong time", edit: func(a *args) {
			s := &a.c.ExtendedSignatures[2]
			s.Timestamp = s.Timestamp.Add(time.Nanosecond)
		}},
		{name: "commit vote marked nil", edit: func(a *args) {
			s := &a.c.ExtendedSignatures[3]
			s.BlockIDFlag, s.Extension, s.ExtensionSignature = null, nil, nil
		}},
		{name: "nil vote marked commit", flags: []types.BlockIDFlag{yes, yes, yes, null}, edit: func(a *args) {
			s := &a.c.ExtendedSignatures[3]
			s.BlockIDFlag, s.ExtensionSignature = yes, raw(64)
		}},
		{name: "signers swapped", edit: func(a *args) {
			s := a.c.ExtendedSignatures
			s[0], s[1] = s[1], s[0]
		}},
		{name: "same signer twice", edit: func(a *args) {
			a.c.ExtendedSignatures[1] = a.c.ExtendedSignatures[0]
		}},
		{name: "unknown signer", edit: func(a *args) {
			a.c.ExtendedSignatures[0].ValidatorAddress = raw(20)
		}},
		{name: "single valid", powers: []int64{10}},
		{name: "single wrong", powers: []int64{10}, edit: func(a *args) {
			a.c.ExtendedSignatures[0].Signature = flip(a.c.ExtendedSignatures[0].Signature)
		}},
		{name: "single for nil", powers: []int64{10}, flags: []types.BlockIDFlag{null}},
		{name: "single nil and wrong", powers: []int64{10}, flags: []types.BlockIDFlag{null}, edit: func(a *args) {
			a.c.ExtendedSignatures[0].Signature = flip(a.c.ExtendedSignatures[0].Signature)
		}},
		{name: "extension unsigned", edit: func(a *args) { a.c.ExtendedSignatures[1].ExtensionSignature = nil }},
		{name: "extension signature wrong", edit: func(a *args) {
			s := &a.c.ExtendedSignatures[3]
			s.ExtensionSignature = flip(s.ExtensionSignature)
		}},
		{name: "extension changed", edit: func(a *args) { a.c.ExtendedSignatures[2].Extension = []byte("other") }},
		{name: "extension on a nil vote", flags: []types.BlockIDFlag{yes, yes, yes, null}, edit: func(a *args) {
			a.c.ExtendedSignatures[3].ExtensionSignature = raw(64)
		}},
	}
	out := []obj{}
	for _, tc := range cases {
		if tc.powers == nil {
			tc.powers = []int64{10, 10, 10, 10}
		}
		vals, keys := validators(len(tc.powers))
		for i, power := range tc.powers {
			vals[i].VotingPower = power
		}
		set, id := types.NewValidatorSet(vals), blockID()
		c := &types.ExtendedCommit{Height: height, Round: 1, BlockID: id}
		for i, val := range set.Validators {
			flag := yes
			if tc.flags != nil {
				flag = tc.flags[i]
			}
			sig := types.ExtendedCommitSig{CommitSig: types.NewCommitSigAbsent()}
			if flag != none {
				sig.CommitSig = types.CommitSig{BlockIDFlag: flag, ValidatorAddress: val.Address, Timestamp: when()}
			}
			c.ExtendedSignatures = append(c.ExtendedSignatures, sig)
			if flag == none {
				continue
			}
			s, key := &c.ExtendedSignatures[i], keys[string(val.Address)]
			s.Signature = sign(key, c.ToCommit().VoteSignBytes(chain, int32(i)))
			if flag == yes {
				s.Extension = []byte{byte(i)}
				s.ExtensionSignature = sign(key, types.VoteExtensionSignBytes(chain, c.GetExtendedVote(int32(i)).ToProto()))
			}
		}
		a := args{chain, height, id, c}
		if tc.edit != nil {
			tc.edit(&a)
		}
		sp, err := set.ToProto()
		check(err)
		third, plain := cmtmath.Fraction{Numerator: 1, Denominator: 3}, a.c.ToCommit()
		out = append(out, obj{
			"name": tc.name, "validators": enc(sp), "commit": enc(a.c.ToProto()),
			"chain_id": a.chain, "height": a.height, "block_id": enc(ptr(a.id.ToProto())),
			"verify":       kind(set.VerifyCommit(a.chain, a.id, a.height, plain)),
			"light":        kind(set.VerifyCommitLight(a.chain, a.id, a.height, plain)),
			"light_all":    kind(set.VerifyCommitLightAllSignatures(a.chain, a.id, a.height, plain)),
			"trusting":     kind(set.VerifyCommitLightTrusting(a.chain, plain, third)),
			"trusting_all": kind(set.VerifyCommitLightTrustingAllSignatures(a.chain, plain, third)),
			"extended":     kind(set.VerifyCommitExtended(a.chain, a.id, a.height, a.c)),
		})
	}
	return out
}

func paramsCase() obj {
	p := params()
	height, next := r.Int63n(100), r.Int63n(120)-10
	update := &pb.ConsensusParams{Abci: &pb.ABCIParams{VoteExtensionsEnableHeight: next}}
	if r.Intn(2) == 0 {
		update.Block = &pb.BlockParams{MaxBytes: r.Int63n(1e9) - 1e6, MaxGas: r.Int63n(9) - 4}
	}
	if r.Intn(2) == 0 {
		update.Evidence = &pb.EvidenceParams{
			MaxAgeNumBlocks: r.Int63n(9) - 1, MaxAgeDuration: time.Duration(r.Int63n(1e11) - 1e9),
			MaxBytes: r.Int63n(1e9) - 1e6,
		}
	}
	after := p.Update(update)
	return obj{
		"pb": enc(ptr(p.ToProto())), "hash": hex.EncodeToString(p.Hash()), "height": height,
		"update": enc(update), "update_ok": p.ValidateUpdate(update, height) == nil,
		"after": enc(ptr(after.ToProto())), "after_ok": after.ValidateBasic() == nil,
	}
}

func resultsCase() obj {
	results, encoded := []*abci.ExecTxResult{}, []string{}
	for i := r.Intn(5); i > 0; i-- {
		res := &abci.ExecTxResult{
			Code: uint32(r.Intn(3)), Data: raw(r.Intn(9)), Log: "log", GasWanted: r.Int63n(1e6),
			GasUsed: r.Int63n(1e6), Codespace: "sdk", Events: []abci.Event{{Type: "e"}},
		}
		results, encoded = append(results, res), append(encoded, enc(res))
	}
	return obj{"results": encoded, "hash": hex.EncodeToString(types.NewResults(results).Hash())}
}

func extendedCommit() *types.ExtendedCommit {
	vals, keys := validators(1 + r.Intn(4))
	set := types.NewValidatorSet(vals)
	ec := commit("ext-1", 1+r.Int63n(99), blockID(), set, keys, 6).WrappedExtendedCommit()
	for i := range ec.ExtendedSignatures {
		if s := &ec.ExtendedSignatures[i]; s.BlockIDFlag == types.BlockIDFlagCommit {
			s.Extension, s.ExtensionSignature = raw(r.Intn(20)), raw(64)
		}
	}
	return ec
}

// One kind of message: a valid example, and how to decode one.
type codec struct {
	example func() proto.Message
	decode  func([]byte) (proto.Message, error)
}

func decoder[M proto.Message, T any](msg func() M, from func(M) (T, error), to func(T) (proto.Message, error)) func([]byte) (proto.Message, error) {
	return func(bz []byte) (proto.Message, error) {
		m := msg()
		if err := proto.Unmarshal(bz, m); err != nil {
			return nil, err
		}
		v, err := from(m)
		if err != nil {
			return nil, err
		}
		return to(v)
	}
}

func must[M proto.Message](m M, err error) proto.Message {
	check(err)
	return m
}

var codecs = map[string]codec{
	"proof": {
		func() proto.Message {
			_, ps := merkle.ProofsFromByteSlices([][]byte{raw(3), raw(3), raw(3)})
			return ps[r.Intn(3)].ToProto()
		},
		decoder(func() *pcrypto.Proof { return new(pcrypto.Proof) }, merkle.ProofFromProto,
			func(p *merkle.Proof) (proto.Message, error) { return p.ToProto(), nil }),
	},
	"vote": {
		func() proto.Message { return vote().ToProto() },
		decoder(func() *pb.Vote { return new(pb.Vote) },
			func(p *pb.Vote) (*types.Vote, error) {
				v, err := types.VoteFromProto(p)
				if err != nil {
					return nil, err
				}
				return v, v.ValidateBasic()
			},
			func(v *types.Vote) (proto.Message, error) { return v.ToProto(), nil }),
	},
	"proposal": {
		func() proto.Message { return proposal().ToProto() },
		decoder(func() *pb.Proposal { return new(pb.Proposal) }, types.ProposalFromProto,
			func(p *types.Proposal) (proto.Message, error) { return p.ToProto(), nil }),
	},
	"part": {
		func() proto.Message {
			return must(types.NewPartSetFromData(raw(50), types.BlockPartSizeBytes).GetPart(0).ToProto())
		},
		decoder(func() *pb.Part { return new(pb.Part) }, types.PartFromProto,
			func(p *types.Part) (proto.Message, error) { return p.ToProto() }),
	},
	"commit": {
		func() proto.Message { return extendedCommit().ToCommit().ToProto() },
		decoder(func() *pb.Commit { return new(pb.Commit) }, types.CommitFromProto,
			func(c *types.Commit) (proto.Message, error) { return c.ToProto(), nil }),
	},
	"extended_commit": {
		func() proto.Message { return extendedCommit().ToProto() },
		decoder(func() *pb.ExtendedCommit { return new(pb.ExtendedCommit) }, types.ExtendedCommitFromProto,
			func(c *types.ExtendedCommit) (proto.Message, error) { return c.ToProto(), nil }),
	},
	"validator_set": {
		func() proto.Message {
			vals, _ := validators(1 + r.Intn(3))
			return must(types.NewValidatorSet(vals).ToProto())
		},
		decoder(func() *pb.ValidatorSet { return new(pb.ValidatorSet) }, types.ValidatorSetFromProto,
			func(s *types.ValidatorSet) (proto.Message, error) { return s.ToProto() }),
	},
	"evidence": {
		func() proto.Message { return must(types.EvidenceToProto(evidence())) },
		decoder(func() *pb.Evidence { return new(pb.Evidence) }, types.EvidenceFromProto,
			func(e types.Evidence) (proto.Message, error) { return types.EvidenceToProto(e) }),
	},
	"block": {
		func() proto.Message {
			_, b := block()
			return must(b.ToProto())
		},
		decoder(func() *pb.Block { return new(pb.Block) }, types.BlockFromProto,
			func(b *types.Block) (proto.Message, error) { return b.ToProto() }),
	},
	"state": {
		func() proto.Message {
			s, _ := stateAt(r.Int63n(2))
			return must(s.ToProto())
		},
		decoder(func() *pstate.State { return new(pstate.State) }, state.FromProto,
			func(s *state.State) (proto.Message, error) { return s.ToProto() }),
	},
}

func mutate(bz []byte) []byte {
	bz = append([]byte{}, bz...)
	i := r.Intn(len(bz))
	switch r.Intn(7) {
	case 0:
		bz[i] ^= 1 << r.Intn(8)
	case 1:
		bz[i] = byte(r.Intn(256))
	case 2:
		return append(bz[:i], bz[i+1:]...)
	case 3:
		return append(bz[:i], append([]byte{byte(r.Intn(256))}, bz[i:]...)...)
	case 4:
		return bz[:i]
	case 5:
		return append(bz, bz...)
	case 6:
		return append(bz, 0xf8, 0x07, byte(r.Intn(128)))
	}
	return bz
}

// Commit signatures with each block ID flag, and with the timestamp absent,
// empty or set.
func commitsWithFlags() []obj {
	out := []obj{}
	field := protowire.AppendBytes
	for _, flag := range []uint64{0, 1, 2, 3, 4, 255, 256, 257, 258, 1 << 32, 1<<32 + 2, math.MaxUint64} {
		for _, stamp := range [][]byte{nil, {3<<3 | 2, 0}, {3<<3 | 2, 2, 1 << 3, 5}} {
			sig := protowire.AppendVarint([]byte{1 << 3}, flag)
			if flag&0xff != 1 {
				sig = field(append(sig, 2<<3|2), raw(20))
				sig = field(append(sig, 4<<3|2), raw(64))
			}
			sig = append(sig, stamp...)
			id := blockID()
			idBz, err := proto.Marshal(ptr(id.ToProto()))
			check(err)
			bz := field([]byte{1 << 3, 9, 3<<3 | 2}, idBz)
			out = append(out, decodeBytes("commit", codecs["commit"], field(append(bz, 4<<3|2), sig)))
		}
	}
	return out
}

func bitsCase() obj {
	show := func(b *bits.BitArray) string {
		out := ""
		for i := 0; i < b.Size(); i++ {
			if b.GetIndex(i) {
				out += "x"
			} else {
				out += "_"
			}
		}
		return out
	}
	fill := 1 + r.Intn(4)
	random := func() *bits.BitArray {
		return bits.NewBitArrayFromFn(1+r.Intn(140), func(int) bool { return r.Intn(4) < fill })
	}
	a, b := random(), random()
	large, small := a, b
	if a.Size() < b.Size() {
		large, small = b, a
	}
	return obj{
		"a": enc(a.ToProto()), "b": enc(b.ToProto()), "a_bits": show(a), "or": show(large.Or(small)),
		"and": show(a.And(b)), "sub": show(a.Sub(b)), "not": show(a.Not()),
		"empty": a.IsEmpty(), "full": a.IsFull(),
	}
}

// One block, each time followed by another field.
func blocksWithFields() []obj {
	_, b := block()
	for len(b.Evidence.Evidence) == 0 || b.Height == 1 {
		_, b = block()
	}
	bp, err := b.ToProto()
	check(err)
	plain, err := bp.Marshal()
	check(err)
	field := func(num byte, value []byte) []byte {
		return append(protowire.AppendVarint([]byte{num<<3 | 2}, uint64(len(value))), value...)
	}
	ninth := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	dup, err := types.EvidenceToProto(duplicateVote())
	check(err)
	attack, err := types.EvidenceToProto(lightAttack())
	check(err)
	dupBz, err := dup.Marshal()
	check(err)
	attackBz, err := attack.Marshal()
	check(err)
	out := []obj{}
	for _, extra := range [][]byte{
		{},
		// Height.
		field(1, append(append([]byte{3 << 3}, ninth[:8]...), 0xff, 0x7e)),
		field(1, append(append([]byte{3 << 3}, ninth...), 0x80, 0x01)),
		field(1, []byte{3 << 3, 0x85, 0x80, 0x00}),
		// Time.
		field(1, field(4, []byte{1 << 3, 5})),
		field(1, field(4, []byte{2 << 3, 5})),
		field(1, field(4, nil)),
		field(1, append(field(4, append([]byte{2 << 3}, append(ninth, 1)...)), field(4, nil)...)),
		// Chain ID.
		field(1, field(2, []byte{0xff, 0xfe})),
		// Evidence.
		field(3, field(1, append(append([]byte{}, dupBz...), dupBz...))),
		field(3, field(1, append(append([]byte{}, dupBz...), attackBz...))),
		field(3, field(1, append(append([]byte{}, attackBz...), dupBz...))),
		field(3, field(1, nil)),
		// Field numbers.
		append(protowire.AppendVarint(nil, 1<<35|1<<3|2), 0),
		append(protowire.AppendVarint(nil, 1<<35|9<<3|2), 0),
		// Groups.
		{9<<3 | 3, 9<<3 | 4},
		{9<<3 | 3, 10<<3 | 4},
		{9<<3 | 3, 10<<3 | 3, 1 << 3, 5, 10<<3 | 4, 9<<3 | 4},
		{9<<3 | 3},
		{9<<3 | 4},
		// Other fields.
		{9 << 3, 5},
		{9<<3 | 1, 1, 2, 3, 4, 5, 6, 7, 8},
		{9<<3 | 5, 1, 2, 3, 4},
		{9<<3 | 5, 1, 2, 3},
		{9<<3 | 6},
		{0<<3 | 2, 0},
		{4 << 3, 1},
	} {
		out = append(out, decodeBytes("block", codecs["block"], append(append([]byte{}, plain...), extra...)))
	}
	return out
}

func decodeCase(name string, c codec, mutations int) obj {
	bz, err := proto.Marshal(c.example())
	check(err)
	for i := 0; i < mutations; i++ {
		bz = mutate(bz)
		if len(bz) == 0 {
			break
		}
	}
	return decodeBytes(name, c, bz)
}

func decodeBytes(name string, c codec, bz []byte) obj {
	out := obj{"kind": name, "pb": hex.EncodeToString(bz), "ok": false}
	func() {
		defer func() {
			if p := recover(); p != nil {
				out["panic"] = true
			}
		}()
		if m, err := c.decode(bz); err == nil {
			out["ok"] = true
			if again := enc(m); again != out["pb"] {
				out["encoded"] = again
			}
		}
	}()
	return out
}

func many(n int, f func() obj) []obj {
	out := make([]obj, n)
	for i := range out {
		out[i] = f()
	}
	return out
}

func main() {
	n := flag.Int("n", 12, "cases of each kind")
	seed := flag.Int64("seed", 1, "random seed")
	flag.Parse()
	r = rand.New(rand.NewSource(*seed))

	decode := []obj{}
	for _, name := range []string{
		"proof", "vote", "proposal", "part", "commit", "extended_commit", "validator_set",
		"evidence", "block", "state",
	} {
		for i := 0; i < 2**n; i++ {
			decode = append(decode, decodeCase(name, codecs[name], i%4))
		}
	}
	decode = append(decode, blocksWithFields()...)
	decode = append(decode, commitsWithFlags()...)
	trees := []obj{}
	for size := 0; size <= 9; size++ {
		trees = append(trees, merkleCase(size))
	}
	room := []obj{}
	for _, vals := range []int{0, 1, 7, 100} {
		max := r.Int63n(1e7) + 1e6
		room = append(room, obj{
			"max_bytes": max, "evidence": 1000, "validators": vals,
			"room": types.MaxDataBytes(max, 1000, vals),
		})
	}
	check(json.NewEncoder(os.Stdout).Encode(obj{
		"merkle": trees, "votes": many(*n, voteCase), "proposals": many(*n, proposalCase),
		"blocks": append(many(*n, func() obj { return blockCase(false) }), blockCase(true)),
		"evidence": append(
			many(*n/2, func() obj { return evidenceCase(duplicateVote()) }),
			many(*n/2, func() obj { return evidenceCase(lightAttack()) })...),
		"validator_sets": append(
			many(*n, func() obj { return setCase(false) }),
			many(*n, func() obj { return setCase(true) })...),
		"rotation": many(*n/2, func() obj { return rotationCase(40) }), "failures": failureCases(),
		"verify": many(3**n, verifyCase), "params": many(2**n, paramsCase),
		"results": many(4, resultsCase), "bits": many(2**n, bitsCase), "room": room, "decode": decode,
	}))
}
