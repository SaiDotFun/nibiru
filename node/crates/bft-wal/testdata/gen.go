//go:build ignore

// Writes signer.json: requests to the Go file signer, its answers, and its
// files. From the repository root:
//
//	go run node/crates/bft-wal/testdata/gen.go > node/crates/bft-wal/testdata/signer.json
package main

import (
	"encoding/hex"
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"time"

	"github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/proto"

	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	pb "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
)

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

func main() {
	r := rand.New(rand.NewSource(1))
	dir, err := os.MkdirTemp("", "signer")
	check(err)
	defer os.RemoveAll(dir)
	keyFile, stateFile := filepath.Join(dir, "key.json"), filepath.Join(dir, "state.json")
	read := func(path string) string {
		bz, err := os.ReadFile(path)
		check(err)
		return string(bz)
	}
	signer := privval.NewFilePV(ed25519.GenPrivKeyFromSecret([]byte("signer test")), keyFile, stateFile)
	signer.Save()
	out := map[string]any{"key_file": read(keyFile), "state_file": read(stateFile)}

	blocks := make([]pb.BlockID, 3) // the first is nil
	for i := 1; i < 3; i++ {
		hash := make([]byte, 32)
		r.Read(hash)
		blocks[i] = pb.BlockID{Hash: hash, PartSetHeader: pb.PartSetHeader{Total: 1, Hash: hash}}
	}
	requests := []map[string]any{}
	height, round := int64(1), int32(0)
	for i := 0; i < 400; i++ {
		// Mostly forward by one step, sometimes back.
		switch r.Intn(8) {
		case 0:
			height, round = height+1, 0
		case 1:
			round++
		}
		h, rd := height, round
		if r.Intn(10) == 0 {
			h -= r.Int63n(2)
			rd = max(0, rd-1)
		}
		chain, stamp := "signer-1", time.Unix(1_700_000_000+r.Int63n(3), 0).UTC()
		if r.Intn(20) == 0 {
			chain = "signer-2"
		}
		signature := []byte{1} // replaced
		req := map[string]any{"chain_id": chain}
		var msg proto.Message
		if r.Intn(3) == 0 {
			p := &pb.Proposal{
				Type: pb.ProposalType, Height: h, Round: rd, PolRound: -1,
				BlockID: blocks[1+r.Intn(2)], Timestamp: stamp, Signature: signature,
			}
			req["proposal"], msg = enc(p), p
			err = signer.SignProposal(chain, p)
		} else {
			v := &pb.Vote{
				Type: pb.SignedMsgType(1 + r.Intn(2)), Height: h, Round: rd, BlockID: blocks[r.Intn(3)],
				Timestamp: stamp, ValidatorAddress: signer.GetAddress(), Signature: signature,
			}
			if v.Type == pb.PrecommitType && len(v.BlockID.Hash) > 0 {
				v.Extension, v.ExtensionSignature = []byte{byte(r.Intn(3))}, signature
			}
			req["vote"], msg = enc(v), v
			err = signer.SignVote(chain, v)
		}
		if err == nil {
			req["signed"] = enc(msg)
		}
		req["state_file"] = read(stateFile)
		requests = append(requests, req)
		if r.Intn(10) == 0 { // restart
			signer = privval.LoadFilePV(keyFile, stateFile)
		}
	}
	out["requests"] = requests
	check(json.NewEncoder(os.Stdout).Encode(out))
}
