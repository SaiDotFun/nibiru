// Command genesis reads each genesis file of its list as a node does, and writes
// the file and the document that the RPC then serves, one pair per line. Run it
// from the root of the repository:
//
//	go run ./node/crates/rpc/testdata/genesis > node/crates/rpc/testdata/genesis/vectors.jsonl
package main

import (
	"encoding/json"
	"fmt"
	"os"

	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

const (
	start = `"genesis_time": "2024-01-02T03:04:05.123400Z", "chain_id": "a<b"`
	key   = `"pub_key": {"type": "tendermint/PubKeyEd25519", "value": "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA="}`
	older = `"consensus_params": {
		"block": {"max_bytes": "22020096", "max_gas": "-1", "time_iota_ms": "1000"},
		"evidence": {"max_age_num_blocks": "100000", "max_age_duration": "172800000000000", "max_bytes": "1048576"},
		"validator": {"pub_key_types": ["ed25519"]},
		"version": {}}`
)

func main() {
	for _, file := range []string{
		`{` + start + `}`,
		`{` + start + `, "initial_height": "0", "app_hash": "", "validators": []}`,
		`{` + start + `, "consensus_params": null, "validators": null, "app_state": null}`,
		`{` + start + `, "initial_height": "7", "app_hash": "0a0B", "other": 1}`,
		`{"app_state": {"z": [1, 1.50, 1e3, "a \" <&>  b\\", {"y" : null}], "a": {} },
		"app_hash": "", ` + older + `, "initial_height": "1", ` + start + `}`,
		`{` + start + `, "validators": [{` + key + `, "power": "10"},
		{"address": "", "name": "x & y", "power": "3", ` + key + `}]}`,
		"{" + start + ", \"app_state\": \"\u2028 \\u003c \\\\\" }",
	} {
		doc, err := types.GenesisDocFromJSON([]byte(file))
		check(err)
		served, err := cmtjson.Marshal(doc)
		check(err)
		line, err := json.Marshal([]string{file, string(served)})
		check(err)
		fmt.Println(string(line))
	}
}
