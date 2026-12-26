// Command gen writes the message schema and the test vectors for the Rust
// transaction crate from the running Go code. From the repo root:
//
//	go run ./node/crates/tx/testdata/gen
//
// For a longer comparison, write more vectors elsewhere and point the Rust
// test at them with TX_VECTORS:
//
//	go run ./node/crates/tx/testdata/gen -n 50 -mutations 20000 -out /tmp/v.json
package main

import (
	"encoding/json"
	"flag"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"

	nibiruapp "github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/eth"
	cryptocodec "github.com/NibiruChain/nibiru/v2/eth/crypto/codec"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	ibctm "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/07-tendermint"
)

const dir = "node/crates/tx"

type legacyMsg interface {
	sdk.Msg
	GetSignBytes() []byte
	Route() string
	Type() string
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// writeLines writes JSON with one entry per line, so diffs stay readable.
func writeLines(path, open, end string, lines []string) {
	out := open + "\n" + strings.Join(lines, ",\n") + "\n" + end + "\n"
	must(os.WriteFile(path, []byte(out), 0o644))
}

func entries[V any](m map[string]V) string {
	lines := []string{}
	for _, k := range sortedKeys(m) {
		lines = append(lines, line(k)+": "+line(m[k]))
	}
	return "{\n" + strings.Join(lines, ",\n") + "\n}"
}

func line(v any) string {
	bz, err := json.Marshal(v)
	must(err)
	return string(bz)
}

// encodingConfig makes the registrations NewNibiruApp makes.
func encodingConfig() nibiruapp.EncodingConfig {
	cfg := nibiruapp.MakeEncodingConfig()
	ibctm.AppModuleBasic{}.RegisterInterfaces(cfg.InterfaceRegistry)
	ibctm.AppModuleBasic{}.RegisterLegacyAminoCodec(cfg.Amino)
	cryptocodec.RegisterInterfaces(cfg.InterfaceRegistry)
	cryptocodec.RegisterCrypto(cfg.Amino)
	eth.RegisterInterfaces(cfg.InterfaceRegistry)
	return cfg
}

func list[V any](items []V) string {
	lines := []string{}
	for _, item := range items {
		lines = append(lines, line(item))
	}
	return "[\n" + strings.Join(lines, ",\n") + "\n]"
}

func main() {
	codectypes.Debug = false // no stack trace per rejected Any
	perMessage := flag.Int("n", 3, "transactions per message type")
	mutations := flag.Int("mutations", 300, "changed copies of those transactions")
	ethereum := flag.Int("eth", 200, "Ethereum messages")
	addresses := flag.Int("addresses", 200, "random address texts")
	reads := flag.Int("reads", 1, "single messages per type, most of them damaged, and as many inside a MsgExec")
	seed := flag.Int64("seed", 1, "random seed")
	text := flag.Bool("text", false, "keep sign bytes instead of their hash")
	out := flag.String("out", filepath.Join(dir, "testdata/vectors.json"), "vector file")
	in := flag.String("in", "", "use the transactions that mainnet.py wrote to this file")
	flag.Parse()

	cfg := encodingConfig()
	s := buildSchema(cfg.InterfaceRegistry)
	writeLines(filepath.Join(dir, "src/schema.json"), "{", "}", []string{
		`"interfaces": ` + entries(s.Interfaces),
		`"codecs": ` + entries(s.Codecs),
		`"messages": ` + entries(s.Messages),
	})

	g := &gen{rng: rand.New(rand.NewSource(*seed)), cfg: cfg, schema: s, text: *text}
	var txs []Vector
	var eths []EthVector
	texts := []addressText{}
	single := []Read{}
	if *in != "" {
		g.chain = appconst.ETH_CHAIN_ID_MAINNET
		bz, err := os.ReadFile(*in)
		must(err)
		raw := []RawTx{}
		must(json.Unmarshal(bz, &raw))
		txs, eths = g.realVectors(raw)
	} else {
		g.chain = appconst.ETH_CHAIN_ID_DEFAULT
		txs, eths = g.vectors(*perMessage, *mutations), g.ethVectors(*ethereum)
		texts = g.addressTexts(*addresses)
		single = g.reads(*reads)
		txs = append(txs, g.execVectors(*reads)...)
	}
	writeLines(*out, "{", "}", []string{
		`"eth_chain": ` + line(g.chain),
		`"txs": ` + list(txs),
		`"eth": ` + list(eths),
		`"addresses": ` + list(texts),
		`"reads": ` + list(single),
	})
}
