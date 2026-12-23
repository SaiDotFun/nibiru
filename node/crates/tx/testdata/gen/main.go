// Command gen writes the message schema and the test vectors for the Rust
// transaction crate from the running Go code. From the repo root:
//
//	go run ./node/crates/tx/testdata/gen
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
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
	must(os.WriteFile(filepath.Join(dir, path), []byte(out), 0o644))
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

func main() {
	app, _ := testapp.NewNibiruTestAppAndContext()
	s := buildSchema(app.InterfaceRegistry())
	writeLines("src/schema.json", "{", "}", []string{
		`"interfaces": ` + entries(s.Interfaces),
		`"codecs": ` + entries(s.Codecs),
		`"messages": ` + entries(s.Messages),
	})
}
