// Prints the app hash vectors for the Rust commitment crate from the Go commit
// info code. From the repo root:
//
//	go run ./node/crates/commitment/testdata/app_hash.go \
//	  > node/crates/commitment/testdata/app_hash.json
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

type store struct {
	Name     string `json:"name"`
	Checksum string `json:"checksum"`
}

type vector struct {
	Stores     []store `json:"stores"`
	AppHash    string  `json:"app_hash"`
	CommitInfo string  `json:"commit_info"`
}

func main() {
	names := []string{"wasm", "bank", "acc", "evm", "staking", "a", "ab", "gov", strings.Repeat("n", 200)}
	var out []vector
	for n := 1; n <= len(names); n++ {
		info := types.CommitInfo{Version: 300}
		v := vector{}
		for _, name := range names[:n] {
			sum := sha256.Sum256([]byte(name))
			info.StoreInfos = append(info.StoreInfos, types.StoreInfo{
				Name: name, CommitId: types.CommitID{Version: 300, Hash: sum[:]},
			})
			v.Stores = append(v.Stores, store{name, hex.EncodeToString(sum[:])})
		}
		bz, err := info.Marshal()
		if err != nil {
			panic(err)
		}
		v.AppHash = hex.EncodeToString(info.Hash())
		v.CommitInfo = hex.EncodeToString(bz)
		out = append(out, v)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	if err := enc.Encode(out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
