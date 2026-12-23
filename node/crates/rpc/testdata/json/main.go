// Command json writes the evidence and the blocks of the bft-types vectors as
// the RPC does, one per line. Run it from the root of the repository:
//
//	go run ./node/crates/rpc/testdata/json > node/crates/rpc/testdata/json/vectors.jsonl
package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"

	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func main() {
	data, err := os.ReadFile("node/crates/bft-types/testdata/vectors.json")
	check(err)
	var vectors struct {
		Evidence, Blocks []struct{ PB string }
	}
	check(json.Unmarshal(data, &vectors))
	for _, v := range vectors.Evidence {
		bz, err := hex.DecodeString(v.PB)
		check(err)
		var pb cmtproto.Evidence
		check(pb.Unmarshal(bz))
		ev, err := types.EvidenceFromProto(&pb)
		check(err)
		write(&ev)
	}
	for _, v := range vectors.Blocks {
		bz, err := hex.DecodeString(v.PB)
		check(err)
		if len(bz) == 0 { // Left out because of its size.
			continue
		}
		var pb cmtproto.Block
		check(pb.Unmarshal(bz))
		block, err := types.BlockFromProto(&pb)
		check(err)
		write(block)
	}
}

func write(v any) {
	out, err := cmtjson.Marshal(v)
	check(err)
	fmt.Println(string(out))
}
