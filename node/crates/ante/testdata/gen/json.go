package main

import (
	"bytes"
	"math/rand"
	"strings"

	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// document is a contract message and whether Go accepts it.
type document struct {
	JSON []byte `json:"json"` // base64
	OK   bool   `json:"ok"`
}

// documents returns the chosen cases, or n random ones when n is not zero.
func documents(n int, seed int64) (out []document) {
	add := func(b []byte) { out = append(out, document{b, wasm.ValidateContractJSON(b) == nil}) }
	if n == 0 {
		for _, text := range []string{
			`{"a":[{"label":"\ud83d\ude00"},{"label":"café"}]}`, `{"a":{"a":1},"b":["a","a"]}`, ` "a:" `, `{"k":"\\","l":"\""}`,
			``, `{"a":`, "\"\xff\"", `"\ud800"`, `{"\udc00":1}`, `{"a":1,"a":2}`, `{"a":1, "\u0061" : 2}`, `{} {}`, `01`,
			`{"\ud83d\ude00":1,"😀":2}`, `"\ud83d\u0041"`, `{"":1,"":2}`, "\ufeff{}", "{}\f", `1e999`, `-0`, "\"\x7f\"", "\"\x1f\"",
		} {
			add([]byte(text))
		}
		return out
	}
	r := rand.New(rand.NewSource(seed))
	for range n {
		b := []byte(randomValue(r, 0))
		if r.Intn(3) == 0 {
			b = spoil(r, b)
		}
		if r.Intn(2000) == 0 {
			b = deep(r, b)
		}
		add(b)
	}
	return out
}

func randomSpace(r *rand.Rand) string {
	if r.Intn(5) > 0 {
		return ""
	}
	if r.Intn(60) == 0 {
		return pick(r, "\f", "\v", "\u00a0", "\ufeff", "\x00", "/**/")
	}
	return pick(r, " ", "\t", "\n", "\r", " \n ")
}

func randomString(r *rand.Rand) string {
	var s strings.Builder
	for range pick(r, 0, 1, 1, 1, 1, 2, 3) {
		s.WriteString(pick(r, "a", "a", `\u0061`, "b", "é", `\u00e9`, `\u00E9`, "e\u0301", "😀", `\ud83d\ude00`, `\uD83D\uDE00`,
			`\"`, `\\`, `/`, `\/`, `\n`, `\u000a`, `\u0000`, ":", "{", "}", "[", "]", ",", "\u2028", "\ufffd", `\ufffd`, "\x7f"))
	}
	if r.Intn(50) == 0 {
		s.WriteString(pick(r, `\ud800`, `\udc00`, `\ud83d\u0061`, `\ud83d\ud83d\ude00`, `\ud83dx`, `\ud83d\n`, `\x41`, `\u12`, `\u12g4`, `\`,
			"\n", "\t", "\x1f", "\xff", "\xc0\x80", "\xed\xa0\x80", "\xf4\x90\x80\x80"))
	}
	return `"` + s.String() + `"`
}

func randomValue(r *rand.Rand, depth int) string {
	kind := r.Intn(8)
	if depth > 5 {
		kind = 2 + r.Intn(6)
	}
	pad := func(s string) string { return randomSpace(r) + s + randomSpace(r) }
	items := make([]string, r.Intn(4))
	switch kind {
	case 0:
		for i := range items {
			items[i] = pad(randomValue(r, depth+1))
		}
		return pad("[" + strings.Join(items, ",") + pick(r, "", randomSpace(r)) + "]")
	case 1, 2:
		if kind == 2 && depth > 5 {
			return "{}"
		}
		for i := range items {
			items[i] = pad(randomString(r)) + ":" + pad(randomValue(r, depth+1))
		}
		return pad("{" + strings.Join(items, ",") + randomSpace(r) + "}")
	case 3, 4:
		return randomString(r)
	case 5:
		return pick(r, "true", "false", "null")
	}
	if r.Intn(40) == 0 {
		return pick(r, "01", "-01", "1.", ".5", "+1", "-", "1e", "1e+", "0x10", "NaN", "Infinity", "True", "nul", "")
	}
	return pick(r, "0", "-0", "1", "-12", "0.5", "-0.0", "1e5", "1E+5", "1e-5", "1e999", "-1.5e-999", "123456789012345678901234567890")
}

// spoil changes, removes, inserts or repeats a few bytes.
func spoil(r *rand.Rand, b []byte) []byte {
	for range 1 + r.Intn(2) {
		if len(b) == 0 {
			return b
		}
		i := r.Intn(len(b))
		j := min(len(b), i+1+r.Intn(6))
		switch r.Intn(5) {
		case 0:
			b[i] ^= byte(1 << r.Intn(8))
		case 1:
			b = append(b[:i:i], b[j:]...)
		case 2:
			b = append(append(b[:i:i], `{}[]",:\u0 `[r.Intn(11)]), b[i:]...)
		case 3:
			b = append(append(b[:j:j], b[i:j]...), b[j:]...)
		case 4:
			b = b[:i]
		}
	}
	return b
}

// deep wraps a value close to the nesting limit of Go's parser.
func deep(r *rand.Rand, b []byte) []byte {
	n := 9_990 + r.Intn(20)
	if r.Intn(2) == 0 {
		return append(append(bytes.Repeat([]byte("["), n), b...), bytes.Repeat([]byte("]"), n)...)
	}
	return append(append(bytes.Repeat([]byte(`{"a":`), n), b...), bytes.Repeat([]byte("}"), n)...)
}
