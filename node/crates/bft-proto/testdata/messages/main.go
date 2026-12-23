// Command messages writes whether our Go reactors accept a message of a peer.
// The Rust reactors must decide the same.
//
//	go run ./node/crates/bft-proto/testdata/messages > node/crates/bft-proto/testdata/messages.txt
//
// Each line has four fields, separated by one space:
//
//	REACTOR OUTCOME BYTES CHANGE
//
// REACTOR is blocksync, consensus, evidence, mempool or statesync. OUTCOME is
// accept, refuse (Go disconnects the peer) or ignore (Go drops the message and
// keeps the peer; no message here has it). BYTES is the message in hex, as it arrives on the channel.
// CHANGE says what was changed in a valid message, and may contain spaces.
//
// The outcome covers the checks that need no state of the node. Go may still
// drop an accepted message later, such as a vote for another height.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"net"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/cosmos/gogoproto/proto"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/blocksync"
	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/consensus"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/libs/bits"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/p2p/mock"
	bcpb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/blocksync"
	cspb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/consensus"
	bitspb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/libs/bits"
	mppb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/mempool"
	sspb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/statesync"
	pb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	versionpb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/version"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/statesync"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/bft/version"
)

var (
	r    = rand.New(rand.NewSource(1))
	when = time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func raw(n int) []byte {
	bz := make([]byte, n)
	r.Read(bz)
	return bz
}

func blockID() types.BlockID {
	return types.BlockID{Hash: raw(32), PartSetHeader: types.PartSetHeader{Total: 3, Hash: raw(32)}}
}

func vote(t pb.SignedMsgType, id types.BlockID) *types.Vote {
	return &types.Vote{
		Type: t, Height: 5, Round: 1, BlockID: id, Timestamp: when,
		ValidatorAddress: raw(20), ValidatorIndex: 2, Signature: raw(64),
	}
}

func bitArray(size int) bitspb.BitArray {
	b := bits.NewBitArray(size)
	b.SetIndex(size/2, true)
	return *b.ToProto()
}

func block() *types.Block {
	id := blockID()
	last := &types.Commit{Height: 4, Round: 1, BlockID: id, Signatures: []types.CommitSig{
		{BlockIDFlag: types.BlockIDFlagCommit, ValidatorAddress: raw(20), Timestamp: when, Signature: raw(64)},
		types.NewCommitSigAbsent(),
	}}
	b := types.MakeBlock(5, []types.Tx{raw(9), raw(1)}, last, nil)
	b.Version = versionpb.Consensus{Block: version.BlockProtocol, App: 1}
	b.ChainID, b.Time, b.LastBlockID = "chain", when, id
	b.ValidatorsHash, b.NextValidatorsHash, b.ConsensusHash = raw(32), raw(32), raw(32)
	b.AppHash, b.LastResultsHash, b.ProposerAddress = raw(8), raw(32), raw(20)
	return b
}

func extendedCommit() *types.ExtendedCommit {
	return &types.ExtendedCommit{Height: 5, Round: 1, BlockID: blockID(), ExtendedSignatures: []types.ExtendedCommitSig{
		{
			CommitSig: types.CommitSig{
				BlockIDFlag: types.BlockIDFlagCommit, ValidatorAddress: raw(20), Timestamp: when, Signature: raw(64),
			},
			Extension: raw(3), ExtensionSignature: raw(64),
		},
		types.NewExtendedCommitSigAbsent(),
	}}
}

func evidence() []*pb.Evidence {
	vals := types.NewValidatorSet([]*types.Validator{
		types.NewValidator(ed25519.GenPrivKeyFromSecret(raw(32)).PubKey(), 10),
		types.NewValidator(ed25519.GenPrivKeyFromSecret(raw(32)).PubKey(), 20),
	})
	a, b := vote(pb.PrecommitType, blockID()), vote(pb.PrecommitType, blockID())
	if a.BlockID.Key() > b.BlockID.Key() {
		a, b = b, a
	}
	b.ValidatorAddress = a.ValidatorAddress
	header := block().Header
	header.ValidatorsHash = vals.Hash()
	commit := &types.Commit{Height: 5, Round: 1, BlockID: blockID(), Signatures: []types.CommitSig{
		{BlockIDFlag: types.BlockIDFlagCommit, ValidatorAddress: raw(20), Timestamp: when, Signature: raw(64)},
	}}
	commit.BlockID.Hash = header.Hash()
	var out []*pb.Evidence
	for _, ev := range []types.Evidence{
		&types.DuplicateVoteEvidence{VoteA: a, VoteB: b, TotalVotingPower: 30, ValidatorPower: 10, Timestamp: when},
		&types.LightClientAttackEvidence{
			ConflictingBlock: &types.LightBlock{
				SignedHeader: &types.SignedHeader{Header: &header, Commit: commit}, ValidatorSet: vals,
			},
			CommonHeight: 4, ByzantineValidators: vals.Validators[:1], TotalVotingPower: 30, Timestamp: when,
		},
	} {
		check(ev.ValidateBasic())
		msg, err := types.EvidenceToProto(ev)
		check(err)
		out = append(out, msg)
	}
	return out
}

// An example of each message. Changes are made to the fields whose path starts
// with `only`, or to none if `asIs` is set.
type example struct {
	reactor string
	msg     proto.Message
	asIs    bool
	only    string
}

func examples() []example {
	precommit := vote(pb.PrecommitType, blockID())
	precommit.Extension, precommit.ExtensionSignature = raw(3), raw(64)
	proposal := types.NewProposal(5, 1, 0, blockID())
	proposal.Timestamp, proposal.Signature = when, raw(64)
	id, partHeader := blockID(), types.PartSetHeader{Total: 3, Hash: raw(32)}
	parts := types.NewPartSetFromData(raw(300), 100)
	part, err := parts.GetPart(1).ToProto()
	check(err)
	validBlock := func(size int) *cspb.NewValidBlock {
		header, have := partHeader.ToProto(), bitArray(size)
		header.Total = uint32(size)
		return &cspb.NewValidBlock{Height: 5, Round: 1, BlockPartSetHeader: header, BlockParts: &have}
	}
	setBits := func(size int) *cspb.VoteSetBits {
		return &cspb.VoteSetBits{Height: 5, Round: 1, Type: pb.PrevoteType, BlockID: id.ToProto(), Votes: bitArray(size)}
	}
	pol := func(size int) *cspb.ProposalPOL {
		return &cspb.ProposalPOL{Height: 5, ProposalPolRound: 0, ProposalPol: bitArray(size)}
	}
	b, err := block().ToProto()
	check(err)

	var out []example
	add := func(reactor string, asIs bool, msgs ...proto.Message) {
		for _, msg := range msgs {
			out = append(out, example{reactor: reactor, msg: msg, asIs: asIs})
		}
	}
	add("consensus", false,
		&cspb.NewRoundStep{Height: 5, Round: 1, Step: 3, SecondsSinceStartTime: 7, LastCommitRound: 1},
		validBlock(3), &cspb.Proposal{Proposal: *proposal.ToProto()}, pol(70),
		&cspb.BlockPart{Height: 5, Round: 1, Part: *part},
		&cspb.Vote{Vote: vote(pb.PrevoteType, id).ToProto()}, &cspb.Vote{Vote: precommit.ToProto()},
		&cspb.HasVote{Height: 5, Round: 1, Type: pb.PrevoteType, Index: 2},
		&cspb.VoteSetMaj23{Height: 5, Round: 1, Type: pb.PrecommitType, BlockID: id.ToProto()},
		setBits(70))
	limit := int(types.MaxBlockPartsCount)
	add("consensus", true, validBlock(limit), validBlock(limit+1),
		pol(types.MaxVotesCount), pol(types.MaxVotesCount+1), setBits(types.MaxVotesCount), setBits(types.MaxVotesCount+1))
	add("blocksync", false, &bcpb.BlockRequest{Height: 5}, &bcpb.NoBlockResponse{Height: 5},
		&bcpb.StatusRequest{}, &bcpb.StatusResponse{Base: 2, Height: 5},
		&bcpb.BlockResponse{Block: b})
	out = append(out, example{
		reactor: "blocksync", only: "BlockResponse.ExtCommit",
		msg: &bcpb.BlockResponse{Block: b, ExtCommit: extendedCommit().ToProto()},
	})
	add("mempool", false, &mppb.Txs{Txs: [][]byte{raw(9), raw(1)}})
	add("mempool", true, &mppb.Txs{})
	add("statesync", false, &sspb.SnapshotsRequest{},
		&sspb.SnapshotsResponse{Height: 5, Format: 1, Chunks: 3, Hash: raw(32), Metadata: raw(4)},
		&sspb.ChunkRequest{Height: 5, Format: 1, Index: 2}, &sspb.ChunkResponse{Height: 5, Format: 1, Index: 2, Chunk: raw(9)},
		&sspb.ChunkResponse{Height: 5, Format: 1, Index: 2, Missing: true})
	evs := evidence()
	add("evidence", false, &pb.EvidenceList{Evidence: []pb.Evidence{*evs[0]}},
		&pb.EvidenceList{Evidence: []pb.Evidence{*evs[1]}})
	add("evidence", true, &pb.EvidenceList{Evidence: []pb.Evidence{*evs[0], *evs[1]}}, &pb.EvidenceList{})
	return out
}

var signed = []int64{
	math.MinInt64, -2, -1, 0, 1, 2, 3, 4, 8, 9, 32, 257, math.MaxInt32, math.MaxInt64,
}

// change calls emit after each change of one value in v, and undoes it.
func change(v reflect.Value, path string, emit func(string)) {
	try := func(what string, x any) {
		old := reflect.New(v.Type()).Elem()
		old.Set(v)
		v.Set(reflect.ValueOf(x).Convert(v.Type()))
		emit(path + " " + what)
		v.Set(old)
	}
	if v.Type() == reflect.TypeOf(time.Time{}) {
		try("= year 1", time.Time{})
		try("= 1970", time.Unix(0, 0).UTC())
		return
	}
	switch v.Kind() {
	case reflect.Bool:
		try("flipped", !v.Bool())
	case reflect.Int32, reflect.Int64:
		for _, n := range signed {
			if n != v.Int() && !v.OverflowInt(n) {
				try(fmt.Sprintf("= %d", n), n)
			}
		}
	case reflect.Uint32, reflect.Uint64:
		for _, n := range []uint64{0, 1, 8, 9, 259, 100_000, 100_001, math.MaxUint32, math.MaxInt64, math.MaxUint64} {
			if n != v.Uint() && !v.OverflowUint(n) {
				try(fmt.Sprintf("= %d", n), n)
			}
		}
	case reflect.String:
		try("empty", "")
		for _, n := range []int{50, 51} {
			try(fmt.Sprintf("of %d bytes", n), string(bytes.Repeat([]byte("a"), n)))
		}
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return
		}
		emitNil := reflect.New(v.Type()).Elem()
		old := reflect.New(v.Type()).Elem()
		old.Set(v)
		v.Set(emitNil)
		emit(path + " missing")
		v.Set(old)
		inner := v.Elem()
		if inner.Kind() == reflect.Pointer { // the pointer in an interface
			inner = inner.Elem()
		}
		change(inner, path, emit)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Field(i).CanSet() {
				change(v.Field(i), path+"."+v.Type().Field(i).Name, emit)
			}
		}
	case reflect.Slice:
		n := v.Len()
		if v.Type().Elem().Kind() == reflect.Uint8 {
			old := v.Bytes()
			if n > 0 {
				try("empty", []byte{})
				try("one byte shorter", old[:n-1])
				other := bytes.Clone(old)
				other[0] ^= 1
				try("other", other)
			}
			try("one byte longer", append(bytes.Clone(old), 1))
			for _, size := range []int{types.MaxSignatureSize, types.MaxSignatureSize + 1} {
				if n == 64 {
					try(fmt.Sprintf("of %d bytes", size), make([]byte, size))
				}
			}
			return
		}
		if n == 0 {
			return
		}
		try("without the last one", v.Slice(0, n-1).Interface())
		longer := reflect.MakeSlice(v.Type(), 0, n+1)
		longer = reflect.Append(reflect.AppendSlice(longer, v), v.Index(n-1))
		try("with the last one twice", longer.Interface())
		for i := 0; i < n; i++ {
			item := v.Index(i)
			if item.Kind() == reflect.Pointer { // a missing item has no encoding
				item = item.Elem()
			}
			change(item, fmt.Sprintf("%s[%d]", path, i), emit)
		}
	}
}

// app has every chunk.
type app struct{ abci.BaseApplication }

func (app) LoadSnapshotChunk(context.Context, *abci.RequestLoadSnapshotChunk) (*abci.ResponseLoadSnapshotChunk, error) {
	return &abci.ResponseLoadSnapshotChunk{Chunk: []byte{1}}, nil
}

var snapshots = func() p2p.Reactor {
	conns := proxy.NewAppConns(proxy.NewLocalClientCreator(app{}), proxy.NopMetrics())
	check(conns.Start())
	reactor := statesync.NewReactor(*config.DefaultStateSyncConfig(), conns.Snapshot(), conns.Query(), statesync.NopMetrics())
	transport := p2p.NewMultiplexTransport(p2p.DefaultNodeInfo{}, p2p.NodeKey{}, p2p.MConnConfig(config.DefaultP2PConfig()))
	reactor.SetSwitch(p2p.NewSwitch(config.DefaultP2PConfig(), transport))
	check(reactor.Start())
	return reactor
}()

var transactions = mempool.NewReactor(config.DefaultMempoolConfig(), nil)

func outcome(reactor string, bz []byte) string {
	verdict := func(err error) string {
		if err != nil {
			return "refuse"
		}
		return "accept"
	}
	if reactor == "evidence" {
		var list pb.EvidenceList
		if err := proto.Unmarshal(bz, &list); err != nil {
			return "refuse"
		}
		for i := range list.Evidence {
			ev, err := types.EvidenceFromProto(&list.Evidence[i])
			if err == nil {
				err = ev.ValidateBasic()
			}
			if err != nil {
				return "refuse"
			}
		}
		return "accept"
	}

	// Two reactors look at the bytes before the message is decoded.
	channel, wrapper := byte(0), p2p.Unwrapper(nil)
	switch reactor {
	case "consensus":
		wrapper = &cspb.Message{}
	case "blocksync":
		wrapper = &bcpb.Message{}
		if err := new(bcpb.SigCountMessage).Unmarshal(bz); err != nil {
			return "refuse"
		}
	case "mempool":
		wrapper = &mppb.Message{}
		if err := transactions.FilterMsgBytes(mempool.MempoolChannel, nil, bz); err != nil {
			return "refuse"
		}
	case "statesync":
		wrapper = &sspb.Message{}
	}
	if err := proto.Unmarshal(bz, wrapper.(proto.Message)); err != nil {
		return "refuse"
	}
	msg, err := wrapper.Unwrap()
	if err != nil {
		return "refuse"
	}
	switch msg := msg.(type) {
	case *mppb.Txs:
		if len(msg.Txs) == 0 {
			return "ignore"
		}
		return "accept"
	case *bcpb.BlockResponse:
		if _, err = types.BlockFromProto(msg.Block); err == nil && msg.ExtCommit != nil {
			_, err = types.ExtendedCommitFromProto(msg.ExtCommit)
		}
		return verdict(err)
	case *sspb.SnapshotsRequest:
		channel = statesync.SnapshotChannel
	case *sspb.SnapshotsResponse:
		if msg.Chunks > config.DefaultStateSyncConfig().MaxSnapshotChunks {
			return "refuse"
		}
		channel = statesync.SnapshotChannel
	case *sspb.ChunkRequest, *sspb.ChunkResponse:
		channel = statesync.ChunkChannel
	}
	switch reactor {
	case "consensus":
		_, err = consensus.MsgFromProto(msg)
	case "blocksync":
		err = blocksync.ValidateMsg(msg)
	case "statesync":
		peer := mock.NewPeer(net.IP{127, 0, 0, 1})
		snapshots.Receive(p2p.Envelope{Src: peer, ChannelID: channel, Message: msg})
		if !peer.IsRunning() {
			return "refuse"
		}
		check(peer.Stop())
	}
	return verdict(err)
}

func main() {
	random := flag.Int("n", 6, "randomly damaged copies of each example")
	seed := flag.Int64("seed", 1, "random seed of the damage")
	flag.Parse()
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	seen := map[string]bool{}
	write := func(reactor string, bz []byte, what string) {
		if key := reactor + string(bz); !seen[key] {
			seen[key] = true
			fmt.Fprintf(out, "%s %s %s %s\n", reactor, outcome(reactor, bz), hex.EncodeToString(bz), what)
		}
	}
	all := examples()
	r = rand.New(rand.NewSource(*seed))
	for _, e := range all {
		name := reflect.TypeOf(e.msg).Elem().Name()
		encode := func() ([]byte, error) {
			if w, ok := e.msg.(p2p.Wrapper); ok {
				return proto.Marshal(w.Wrap())
			}
			return proto.Marshal(e.msg)
		}
		valid, err := encode()
		check(err)
		write(e.reactor, valid, name+" unchanged")
		if e.asIs {
			continue
		}
		change(reflect.ValueOf(e.msg).Elem(), name, func(what string) {
			if !strings.HasPrefix(what, e.only) {
				return
			}
			// Some values have no encoding.
			if bz, err := encode(); err == nil {
				write(e.reactor, bz, what)
			}
		})
		for i := 0; i < *random && len(valid) > 0; i++ {
			bz := bytes.Clone(valid)
			at := r.Intn(len(bz))
			switch i % 3 {
			case 0:
				bz[at] ^= 1 << r.Intn(8)
			case 1:
				bz = bz[:at]
			case 2:
				bz = append(bz[:at], bz[at+1:]...)
			}
			write(e.reactor, bz, name+" with damaged bytes")
		}
	}
	for _, reactor := range []string{"blocksync", "consensus", "evidence", "mempool", "statesync"} {
		write(reactor, nil, "nothing")
		write(reactor, []byte{0xfa, 0x07, 0x00}, "an unknown message")
	}
}
