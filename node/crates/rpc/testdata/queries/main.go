// Command queries writes what the subscription code makes of many queries, for
// the tests of the Rust parser. Run it from the root of the repository:
//
//	go run ./node/crates/rpc/testdata/queries > node/crates/rpc/testdata/queries/vectors.jsonl
package main

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/NibiruChain/nibiru/v2/bft/rpc/core"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
)

type vector struct {
	Query     string `json:"query"`
	Canonical string `json:"canonical"`
	Error     string `json:"error"`
	Slim      string `json:"slim"`
	SlimError string `json:"slim_error"`
	Matches   []bool `json:"matches"`
}

// samples are the same as in query_test.rs.
var samples = []map[string][]string{
	{"tm.event": {"Tx"}, "tx.height": {"5"}, "a.b": {"x"}},
	{
		"tm.event": {"NewBlock"},
		"a.b":      {"10.50unibi", "yy"},
		"a.b.c":    {"100000000000000000000000000000001"},
		"t.t":      {"2024-05-06T07:08:09.5+02:00"},
		"t.d":      {"2024-05-06"},
	},
	{"a.n": {"-5"}, "a.b": {""}, "a.z": {"007"}},
}

func queries() []string {
	list := []string{
		"", " ", "x", "a.b", "a.b =", "a.b = x", "a.b = 'x", "a.b = 'x' extra", "a.b == 'x'",
		"a.b='x'", " a.b  =  'x' ", "a.b = ''", "a.b CONTAINS 'y'", "a.b CONTAINS ''", "a.b CONTAINS 5",
		"a.b EXISTS", "a EXISTS", "a.b.c EXISTS", "a = ''", "a CONTAINS ''", "a.b EXISTS EXISTS",
		"tm.event = 'Tx'", "tm.event='Tx' AND a.b='x'", "tm.event = 'NewBlock' AND a.b = 'yy'",
		"tm.event='Tx' OR tm.event='NewBlock'", "(tm.event='Tx' OR tm.event='NewBlock') AND a.b='x'",
		"a.b='x' AND (tm.event='Tx' OR tm.event='NewBlockEvents')", "((a.b='x'))", "(a.b='x'", "a.b='x')", "()",
		"a.b='x' AND", "a.b='x' OR", "AND a.b='x'", "OR", "AND EXISTS", "a.b='x' AND AND EXISTS",
		"a.b='x' AND (a.b='x' AND a.n EXISTS) AND a.z EXISTS", "a.b='x' OR (a.b='y' OR a.b='z')",
		"a.b='x' AND (a.b='1' OR a.b='2') AND a.n EXISTS AND (a.b='3' OR a.b='4')",
		"(a.b='x' OR a.b='y') AND (a.n EXISTS)", "a.b='x' OR a.b='y' AND a.n EXISTS", "a.b <= 'x'", "a.b < 'x'",
		"a.b = \"x\"", "a.b ! 5", "a.b = -5", "a.b = +5", "é.ü = 'é'", "a.b = 'é' é", "1a.b = 'x'",
		"slim.x = 'a<b>&'", "x.y = 'a\"b\\c'", "x.y='1'AND x.z='2'", "x.yAND = '1'", "tx.height>4AND a.b='x'",
		"tx.hash = 'AB' AND tm.event='Tx'", "tx.height = 5 AND tm.event='Tx' AND a.b='x'",
		"tm.event='Tx' AND a.b='x' AND a.c='y'", "tm.event='Tx' AND a.b.c='x'", "tm.event='Tx' AND a.mode='x'",
		"tm.event='Tx' AND ab='x'", "tm.event='Tx' AND .b='x'", "tm.event='Tx' AND a.='x'", "tm.event='Tx' AND a.b=''",
		"tm.event='Tx' AND a.b=5", "tm.event='Tx' AND a.b EXISTS", "tm.event EXISTS AND a.b='x'",
		"tm.event='Tx' AND tm.event='NewBlockEvents' AND a.b='x'", "tm.event='Vote' AND a.b='x'",
		"tm.event='NewBlockEvents' AND a.b='<x>'", "a.b='x' AND a.b='y'",
		"tm.event='Tx' AND (a.b='x' OR a.b='y')", "tm.event='Tx' AND a.b='x' OR tm.event='NewBlockEvents' AND c.d='y'",
	}
	for _, op := range []string{"=", "<", "<=", ">", ">="} {
		for _, tag := range []string{"a.b", "a.b.c", "a.z", "a.n", "t.t", "t.d", "tx.height"} {
			for _, arg := range []string{
				"5", "10.5", "10.", "10.51", "007", "100000000000000000000000000000001", "100000000000000000000000000000002",
				"TIME 2024-05-06T05:08:09.5Z", "TIME 2024-05-06T05:08:09.6Z", "DATE 2024-05-06", "DATE 2024-05-07",
			} {
				list = append(list, tag+" "+op+" "+arg)
			}
		}
	}
	for _, arg := range []string{
		"TIME", "TIME ", "TIME 5", "TIME 2024-02-30T00:00:00Z", "TIME 0999-01-01T00:00:00Z", "TIME 3000-01-01T00:00:00Z",
		"TIME 2024-02-29T00:00:00-23:59", "TIME 2024-02-29T00:00:00", "TIME  2024-02-29T00:00:00Z", "DATE", "DATE x",
		"DATE 2023-02-29", "DATE 0000-01-01", "DATE 2024-2-1", "DATE 2024-02-01T", "TIMES", "5x", "5.5.5", "5 5", ".5",
	} {
		list = append(list, "a.b = "+arg)
	}
	for _, n := range []int{8, 9} {
		list = append(list, strings.Repeat("(", n)+"a.b='x'"+strings.Repeat(")", n))
	}
	for _, n := range []int{32, 33} {
		many := strings.TrimSuffix(strings.Repeat("a.b='x' AND ", n), " AND ")
		list = append(list, many, many+" AND (a.n EXISTS)", strings.ReplaceAll(many, "AND", "OR"))
	}
	pair := "(a.b='1' OR a.b='2')"
	for _, n := range []int{4, 5} {
		list = append(list, strings.TrimSuffix(strings.Repeat(pair+" AND ", n), " AND "))
	}
	for _, n := range []int{504, 505, 506} {
		list = append(list, "a.b='"+strings.Repeat("x", n)+"'")
	}
	return list
}

func main() {
	out := json.NewEncoder(os.Stdout)
	for _, text := range queries() {
		v := vector{Query: text, Matches: []bool{}}
		q, err := core.ParseSubscriptionQuery(text)
		if err != nil {
			v.Error = err.Error()
		} else {
			v.Canonical = q.String()
			if live, err := eventsearch.CompileLiveFilter(q.Expression()); err != nil {
				v.SlimError = err.Error()
			} else {
				v.Slim = live.String()
			}
			for _, events := range samples {
				matches, err := q.Matches(events)
				if err != nil {
					panic(err)
				}
				v.Matches = append(v.Matches, matches)
			}
		}
		if err := out.Encode(v); err != nil {
			panic(err)
		}
	}
}
