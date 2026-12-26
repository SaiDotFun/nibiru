// Records the texts that Go's encoding/json gives for JSON it does not parse,
// as [JSON, text] pairs in hex. The text is empty for valid JSON.
//
//	go run ./node/crates/tx/testdata/gen_json > node/crates/tx/testdata/json_errors.json
//	go run ./node/crates/tx/testdata/gen_json 7 100000 > large.json
//	go run ./node/crates/tx/testdata/gen_json printable
//
// The arguments are the seed and the number of random texts.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strconv"
)

var chosen = []string{
	"", " ", "\n\t\r ", "\v1", "\u00a01", "\ufeff{}", "{", "[", "}", "]", ",", ":", "{]", "[}", "[1}", `{"a":1]`,
	"n", "nul", "nulL", "null", "nullx", "null null", "t", "tru", "trux", "f", "fals", "False", "fa\"", "nu\x80", "nu\n",
	"-", "--1", "+1", "01", "-01", "1.", "1.x", ".5", "1e", "1e+", "1e+x", "1E5", "1.5e-3", "1.5.5", "1 2", "0x10", "-a", "NaN",
	`"`, `"a`, `"\`, `"\q"`, `"\'"`, `"\u"`, `"\u12"`, `"\u12`, `"\u123`, `"\u12g4"`, `"\uD800"`, `"\ud800\u12"`, `"\u00e9"`,
	"\"\\\x80\"", "\"\\\u00e9\"", "\"\\`\"", "\"\\ \"", "\"\\u12\u00e9\"", "\"\\u\ufffd1\"", "\"\\u\x80123\"", `"\u"a`, `"\u""""`,
	"\"\n\"", "\"\x00\"", "\"\x7f\"", "\"\x80\"", "\"\xc3", "\"\xc3\"", "\"\u2028\"", "'a'", "`", "\\", "\x00", "\x7f", "\x80", "\xc3",
	"\u00e9", "\u200b", "\u0301", "\U0001f600", "\U0010ffff", "\ufffd", "\u2028", "\ud7ff", "\ue000", "\u00ad", "\u0378", "\U000e0001",
	`{}`, `{ }`, `{,}`, `{a:1}`, `{'a':1}`, `{1:2}`, `{"a"}`, `{"a" 1}`, `{"a":}`, `{"a":,}`, `{"a":1,}`, `{"a":1 "b":2}`, `{"a":1,,}`,
	`{"a"`, `{"a":`, `{"a":1`, `{"a":1,`, `{"a":1,"a":2}`, `{"a":1};`, "{\"a\x80\":1}", "{\"a\n\":1}", `{null:1}`,
	`[]`, `[ ]`, `[,]`, `[1,]`, `[1 2]`, `[1,,2]`, `[1`, `[1,`, `[1]]`, `[1:2]`, `["a":1]`, `[tru]`, `[1.]`, `[-]`, `{"a":[1,{"b":nul}]}`,
	`{}}`, `{} {}`, `[] x`, `/* a */ 1`, `1 // a`, "1\x00", "1\u00a0", `"a" "b"`, `"a"b`,
}

var valid = []string{
	`{"ok":{"messages":[{"id":0,"msg":{"bank":{"send":{"to_address":"nibi1","amount":[{"denom":"unibi","amount":"5"}]}}},"gas_limit":null,"reply_on":"never"}],"attributes":[],"events":[],"data":null}}`,
	`{"symbol":"btc:usd","price_18":"1000000000000000000","decimals":8,"update_time_seconds":1700000000}`,
	`[1, -2.5e+10, true, false, null, "é \u00e9 \n \ud83d\ude00", {"a": {}, "b": []}]`,
	" { \"a\" : [ 0 , 1.0 ] ,\n\t\"b\" : \"\\\\\" } ",
}

var pieces = []string{"{", "}", "[", "]", ",", ":", "\"", "\\", "\\u", "\\ud83d", "0", "1", "-", ".", "e", "null", "true", "false", " ", "\n",
	"\x00", "\x1f", "\x7f", "\x80", "\xc3", "\xff", "é", "\u200b", "\ufffd", "\U0010ffff", "'", "`", "a", "u", "/"}

// change breaks a valid text in one to three places.
func change(rng *rand.Rand) string {
	s := valid[rng.Intn(len(valid))]
	for range 1 + rng.Intn(3) {
		i := rng.Intn(len(s) + 1)
		switch rng.Intn(5) {
		case 0:
			s = s[:i]
		case 1:
			s = s[:i] + s[min(len(s), i+1+rng.Intn(4)):]
		case 2:
			s = s[:i] + pieces[rng.Intn(len(pieces))] + s[i:]
		case 3:
			s = s[:i] + pieces[rng.Intn(len(pieces))] + s[min(len(s), i+1):]
		case 4:
			s = s[:i] + string(rune(rng.Intn(0x11_0000))) + s[min(len(s), i+1):]
		}
	}
	return s
}

func main() {
	seed, count := 1, 1_500
	if len(os.Args) == 3 {
		seed, _ = strconv.Atoi(os.Args[1])
		count, _ = strconv.Atoi(os.Args[2])
	}
	if len(os.Args) == 2 && os.Args[1] == "printable" {
		// One byte per character, 1 if strconv.IsPrint, for the hash in the test.
		all := []byte{}
		for c := rune(0); c <= 0x10_ffff; c++ {
			if c < 0xd800 || c > 0xdfff {
				all = append(all, map[bool]byte{true: 1}[strconv.IsPrint(c)])
			}
		}
		fmt.Printf("%x\n", sha256.Sum256(all))
		return
	}
	rng := rand.New(rand.NewSource(int64(seed)))
	texts := chosen
	for range count {
		texts = append(texts, change(rng))
	}
	for range count / 3 {
		s := ""
		for range rng.Intn(8) {
			s += pieces[rng.Intn(len(pieces))]
		}
		texts = append(texts, s)
	}
	out := json.NewEncoder(os.Stdout)
	fmt.Println("[")
	for i, s := range texts {
		var value any
		err := json.Unmarshal([]byte(s), &value)
		text := ""
		if syntax := new(json.SyntaxError); errors.As(err, &syntax) {
			text = err.Error()
		} else if err != nil {
			fmt.Fprintf(os.Stderr, "%q: another error: %v\n", s, err)
		}
		if i > 0 {
			fmt.Print(",")
		}
		if err := out.Encode([2]string{hex.EncodeToString([]byte(s)), hex.EncodeToString([]byte(text))}); err != nil {
			panic(err)
		}
	}
	fmt.Println("]")
}
