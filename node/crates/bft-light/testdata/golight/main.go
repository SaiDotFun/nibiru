// Command golight compares the Rust light client with bft/light.
//
//	go run ./node/crates/bft-light/testdata/golight vectors > node/crates/bft-light/testdata/vectors.json
//
// writes random header pairs and what light.Verify says about each.
//
//	go run ./node/crates/bft-light/testdata/golight serve
//
// serves a chain whose validators keep changing, on two addresses with Go's own
// RPC encoding. It prints one line of JSON with the addresses, the heights that
// Go's light client asked for, and the state that Go's state sync builds. It
// exits when its standard input closes.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"os"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/proto"

	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/tmhash"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtmath "github.com/NibiruChain/nibiru/v2/bft/libs/math"
	"github.com/NibiruChain/nibiru/v2/bft/light"
	"github.com/NibiruChain/nibiru/v2/bft/light/provider"
	lighthttp "github.com/NibiruChain/nibiru/v2/bft/light/provider/http"
	lightdb "github.com/NibiruChain/nibiru/v2/bft/light/store/db"
	cmtstate "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/state"
	cmtversion "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/version"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpcserver "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/server"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/statesync"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/bft/version"
)

const (
	chainID = "light"
	last    = 60 // height of the served chain
	target  = 40 // height of the state
	perPage = 4  // fewer than the validators, so that clients need two pages
)

var r = rand.New(rand.NewSource(1))

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "vectors" {
		vectors()
	} else {
		serve()
	}
}

func raw(n int) []byte {
	bz := make([]byte, n)
	r.Read(bz)
	return bz
}

func genKeys(n int) []ed25519.PrivKey {
	keys := make([]ed25519.PrivKey, n)
	for i := range keys {
		keys[i] = ed25519.GenPrivKeyFromSecret(raw(32))
	}
	return keys
}

// block signs a header by the validators in set. sign says what validator i
// does: 'c' for the block, 'n' for nil, 'a' absent, 'x' a wrong signature.
func block(header *types.Header, id types.BlockID, set *types.ValidatorSet,
	keys []ed25519.PrivKey, sign func(i int) byte,
) *types.LightBlock {
	byAddress := map[string]ed25519.PrivKey{}
	for _, key := range keys {
		byAddress[string(key.PubKey().Address())] = key
	}
	id.Hash = header.Hash()
	commit := &types.Commit{Height: header.Height, BlockID: id}
	for i, val := range set.Validators {
		sig := types.NewCommitSigAbsent()
		if kind := sign(i); kind != 'a' {
			sig = types.CommitSig{
				BlockIDFlag: types.BlockIDFlagCommit, ValidatorAddress: val.Address,
				Timestamp: header.Time.Add(time.Second),
			}
			if kind == 'n' {
				sig.BlockIDFlag = types.BlockIDFlagNil
			}
		}
		commit.Signatures = append(commit.Signatures, sig)
	}
	for i, val := range set.Validators {
		sig := &commit.Signatures[i]
		if sig.BlockIDFlag == types.BlockIDFlagAbsent {
			continue
		}
		var err error
		sig.Signature, err = byAddress[string(val.Address)].Sign(commit.VoteSignBytes(header.ChainID, int32(i)))
		check(err)
		if sign(i) == 'x' {
			sig.Signature[5] ^= 1
		}
	}
	return &types.LightBlock{
		SignedHeader: &types.SignedHeader{Header: header, Commit: commit}, ValidatorSet: set,
	}
}

func newHeader(height int64, at time.Time, set, next *types.ValidatorSet) *types.Header {
	return &types.Header{
		Version: cmtversion.Consensus{Block: version.BlockProtocol, App: 3},
		ChainID: chainID, Height: height, Time: at,
		LastBlockID:    partsID(raw(32)),
		LastCommitHash: raw(32), DataHash: raw(32), EvidenceHash: raw(32),
		ValidatorsHash: set.Hash(), NextValidatorsHash: next.Hash(),
		ConsensusHash: types.DefaultConsensusParams().Hash(),
		AppHash:       raw(8), LastResultsHash: raw(32),
		ProposerAddress: set.GetProposer().Address,
	}
}

func partsID(hash []byte) types.BlockID {
	return types.BlockID{Hash: hash, PartSetHeader: types.PartSetHeader{Total: 1, Hash: tmhash.Sum(hash)}}
}

func randomSet(keys []ed25519.PrivKey) *types.ValidatorSet {
	var vals []*types.Validator
	for _, i := range r.Perm(len(keys))[:3+r.Intn(3)] {
		vals = append(vals, types.NewValidator(keys[i].PubKey(), 1+r.Int63n(50)))
	}
	return types.NewValidatorSet(vals)
}

type vector struct {
	Trusted     string `json:"trusted"`
	New         string `json:"new"`
	Period      int64  `json:"period_ms"`
	Drift       int64  `json:"drift_ms"`
	Now         int64  `json:"now_ms"`
	Numerator   int64  `json:"numerator"`
	Denominator int64  `json:"denominator"`
	Want        string `json:"want"`
}

func vectors() {
	out := []vector{}
	counts := map[string]int{}
	pool := genKeys(6)
	start := time.UnixMilli(1_700_000_000_000).UTC()
	const drift = 10 * time.Second
	for len(out) < 160 {
		set, next := randomSet(pool), randomSet(pool)
		all := func(int) byte { return 'c' }
		trusted := block(newHeader(10, start, set, next), partsID(raw(32)), set, pool, all)

		height := 10 + 1 + r.Int63n(3)
		newSet := set
		if height == 11 || r.Intn(3) > 0 {
			newSet = next
		}
		at, now := start.Add(time.Minute), start.Add(time.Hour)
		period := 2 * time.Hour
		switch r.Intn(20) {
		case 0:
			at = start // not later
		case 1:
			now = at.Add(-drift) // the first time that is too early
		case 2:
			now = at.Add(-drift + time.Millisecond)
		case 3:
			period = now.Sub(start) // just expired
		case 4:
			period = now.Sub(start) + time.Millisecond
		case 5:
			height = 9 + r.Int63n(2)
		case 6:
			newSet = randomSet(pool) // not the announced one, if adjacent
		}
		kinds := make([]byte, newSet.Size())
		for i := range kinds {
			kinds[i] = "cccccccccccccnaax"[r.Intn(17)]
		}
		header := newHeader(height, at, newSet, next)
		if r.Intn(25) == 0 {
			header.ChainID = "other"
		}
		fresh := block(header, partsID(raw(32)), newSet, pool, func(i int) byte { return kinds[i] })
		if r.Intn(25) == 0 {
			fresh.Commit.BlockID.Hash = raw(32)
		}
		levels := []cmtmath.Fraction{{Numerator: 1, Denominator: 3}, {Numerator: 1, Denominator: 2}, {Numerator: 2, Denominator: 3}, {Numerator: 1, Denominator: 1}}
		level := levels[r.Intn(len(levels))]

		want := "ok"
		err := light.Verify(trusted.SignedHeader, trusted.ValidatorSet, fresh.SignedHeader,
			fresh.ValidatorSet, period, now, drift, level)
		switch err.(type) {
		case nil:
		case light.ErrOldHeaderExpired:
			want = "expired"
		case light.ErrNewValSetCantBeTrusted:
			want = "untrusted"
		default:
			want = "invalid"
		}
		counts[want]++
		out = append(out, vector{
			Trusted: encode(trusted), New: encode(fresh),
			Period: period.Milliseconds(), Drift: drift.Milliseconds(), Now: now.UnixMilli(),
			Numerator: int64(level.Numerator), Denominator: int64(level.Denominator), Want: want,
		})
	}
	fmt.Fprintln(os.Stderr, counts)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	check(enc.Encode(out))
}

func encode(b *types.LightBlock) string {
	pb, err := b.ToProto()
	check(err)
	return marshal(pb)
}

func marshal(m proto.Message) string {
	bz, err := proto.Marshal(m)
	check(err)
	return hex.EncodeToString(bz)
}

// makeChain replaces one of six validators every third block.
func makeChain() []*types.LightBlock {
	keys := genKeys(last/3 + 7)
	window := func(height int64) *types.ValidatorSet {
		var vals []*types.Validator
		for i, key := range keys[height/3 : height/3+6] {
			vals = append(vals, types.NewValidator(key.PubKey(), int64(10+i%2)))
		}
		return types.NewValidatorSet(vals)
	}
	begin := time.Now().UTC().Add(-2 * time.Hour)
	var chain []*types.LightBlock
	id := partsID(raw(32))
	for h := int64(1); h <= last; h++ {
		set := window(h)
		header := newHeader(h, begin.Add(time.Duration(h)*time.Minute), set, window(h+1))
		header.LastBlockID = id
		b := block(header, partsID(raw(32)), set, keys, func(i int) byte {
			if int64(i) == h%12 { // half of the blocks lack one signature
				return 'a'
			}
			return 'c'
		})
		id = b.Commit.BlockID
		chain = append(chain, b)
	}
	return chain
}

// listen serves the chain like bft/rpc/core does, including its error texts.
func listen(chain []*types.LightBlock) string {
	at := func(height *int64) (*types.LightBlock, error) {
		if height == nil {
			return chain[last-1], nil
		}
		if *height > last {
			return nil, fmt.Errorf("height %d must be less than or equal to the current blockchain height %d", *height, last)
		}
		if *height < 1 {
			return nil, fmt.Errorf("height %d is not available, lowest height is 1", *height)
		}
		return chain[*height-1], nil
	}
	commit := func(_ *rpctypes.Context, height *int64) (*ctypes.ResultCommit, error) {
		b, err := at(height)
		if err != nil {
			return nil, err
		}
		return ctypes.NewResultCommit(b.Header, b.Commit, true), nil
	}
	validators := func(_ *rpctypes.Context, height *int64, page, _ *int) (*ctypes.ResultValidators, error) {
		b, err := at(height)
		if err != nil {
			return nil, err
		}
		vals := b.ValidatorSet.Validators
		from := min((*page-1)*perPage, len(vals))
		some := vals[from:min(from+perPage, len(vals))]
		return &ctypes.ResultValidators{BlockHeight: b.Height, Validators: some, Count: len(some), Total: len(vals)}, nil
	}
	params := func(_ *rpctypes.Context, height *int64) (*ctypes.ResultConsensusParams, error) {
		b, err := at(height)
		if err != nil {
			return nil, err
		}
		return &ctypes.ResultConsensusParams{BlockHeight: b.Height, ConsensusParams: *types.DefaultConsensusParams()}, nil
	}
	mux := http.NewServeMux()
	rpcserver.RegisterRPCFuncs(mux, map[string]*rpcserver.RPCFunc{
		"commit":           rpcserver.NewRPCFunc(commit, "height"),
		"validators":       rpcserver.NewRPCFunc(validators, "height,page,per_page"),
		"consensus_params": rpcserver.NewRPCFunc(params, "height"),
	}, cmtlog.NewNopLogger())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(err)
	go func() {
		check(rpcserver.Serve(listener, mux, cmtlog.NewNopLogger(), rpcserver.DefaultConfig()))
	}()
	return "http://" + listener.Addr().String()
}

// recorder notes the heights that a client asks for.
type recorder struct {
	provider.Provider
	heights []int64
}

func (p *recorder) LightBlock(ctx context.Context, height int64) (*types.LightBlock, error) {
	p.heights = append(p.heights, height)
	return p.Provider.LightBlock(ctx, height)
}

func serve() {
	chain := makeChain()
	urls := []string{listen(chain), listen(chain)}
	ctx := context.Background()
	trust := light.TrustOptions{Period: 24 * time.Hour, Height: 1, Hash: chain[0].Hash()}

	primary, err := lighthttp.New(chainID, urls[0])
	check(err)
	witness, err := lighthttp.New(chainID, urls[1])
	check(err)
	asked := &recorder{Provider: primary}
	client, err := light.NewClient(ctx, chainID, trust, asked, []provider.Provider{witness},
		lightdb.New(dbm.NewMemDB(), ""))
	check(err)
	_, err = client.VerifyLightBlockAtHeight(ctx, last, time.Now())
	check(err)

	states, err := statesync.NewLightClientStateProvider(ctx, chainID, cmtstate.Version{}, 1, urls,
		trust, cmtlog.NewNopLogger())
	check(err)
	state, err := states.State(ctx, target)
	check(err)
	statePB, err := state.ToProto()
	check(err)
	commit, err := states.Commit(ctx, target)
	check(err)

	check(json.NewEncoder(os.Stdout).Encode(map[string]any{
		"urls": urls, "hash": hex.EncodeToString(trust.Hash), "asked": asked.heights,
		"state": marshal(statePB), "commit": marshal(commit.ToProto()),
	}))
	_, _ = io.Copy(io.Discard, os.Stdin)
}
