package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func newJudge(node server) *tipJudge { return &tipJudge{node, make(map[string]Response)} }

// The node was at height 40 when the client asked, and the index at 38.
func TestTipAnswersAreJudgedByWhatTheyLeaveOut(t *testing.T) {
	const newest, covered = 40, 38
	node := server{cosmos: testServer(t, testNode(t, "", 60), nil)}
	judge := newJudge(node)
	notIndexed := Response{Status: 200, Body: map[string]any{"error": map[string]any{"data": "heights 40..=40 are not indexed"}}}
	otherError := Response{Status: 200, Body: map[string]any{"error": map[string]any{"data": "too many searches"}}}
	// A block without transactions does not show in tx_search. Every block has
	// events.
	shows := func(method string, height int64) bool {
		txs, _ := testChain.Body(height)
		return method != "tx_search" || len(txs) > 0
	}

	for _, method := range []string{"tx_search", "block_search", "event_search"} {
		for _, bound := range []int64{newest, newest + 1} {
			a := tipAnswer{method: method, newest: newest, bound: bound, covered: covered}
			expect := func(want string) verdict {
				t.Helper()
				v, err := judge.judge(a)
				require.NoError(t, err)
				require.Equal(t, want, v.kind, "%s up to %d", method, bound)
				require.Equal(t, shows(method, newest), v.telling)
				return v
			}
			for upper := a.low(); upper <= bound; upper++ {
				var err error
				a.reply, err = node.upTo(method, a.low(), upper)
				require.NoError(t, err)
				seen := upper
				for seen < bound && !shows(method, seen+1) {
					seen++
				}
				want := short
				switch {
				case seen >= newest:
					want = complete
				case bound == newest && method == "event_search":
					want = declared
				case bound > newest && seen >= covered:
					want = behind
				}
				require.Equal(t, seen, expect(want).upTo)
			}
			a.reply = notIndexed
			expect(refused)
			a.reply = otherError
			expect(wrong)
			// The end is there and something before it is not.
			for _, upper := range []int64{covered, bound} {
				var err error
				a.reply, err = node.upTo(method, a.low()+1, upper)
				require.NoError(t, err)
				if shows(method, a.low()) {
					expect(wrong)
				}
			}
		}
	}
}

func TestTipSeesMissingLogs(t *testing.T) {
	node := server{eth: fakeEth(t, nil)} // logs in blocks 2 and 5
	judge := newJudge(node)
	for _, test := range []struct {
		newest, bound, covered, upper int64
		kind                          string
		telling                       bool
	}{
		{5, 5, 0, 5, complete, true},
		{5, 5, 0, 4, short, true},
		{5, 6, 4, 5, complete, true},
		{5, 6, 4, 4, behind, true},
		{5, 6, 5, 4, short, true},
		{5, 6, 2, 1, short, true},
		{5, 6, 0, 0, behind, true}, // nothing was indexed yet
		{4, 5, 3, 4, complete, false},
		{4, 5, 3, 5, complete, false},
		{6, 6, 0, 5, complete, false},
		{2, 2, 0, 1, short, true},
	} {
		a := tipAnswer{method: "eth_getLogs", newest: test.newest, bound: test.bound, covered: test.covered}
		var err error
		a.reply, err = node.upTo(a.method, a.low(), test.upper)
		require.NoError(t, err)
		v, err := judge.judge(a)
		require.NoError(t, err)
		require.Equal(t, test.kind, v.kind, "%+v", test)
		require.Equal(t, test.telling, v.telling, "%+v", test)
	}
}

func TestCoveredReadsBothIndexes(t *testing.T) {
	answer := func(body string) server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }))
		t.Cleanup(s.Close)
		return server{cosmos: NewClient(s.URL)}
	}
	cosmos, eth, err := answer(`{"result":{"coverage":[{"min_height":"1","max_height":"5"},{"min_height":"8","max_height":"20"}],"evm_coverage":[{"min_height":"1","max_height":"19"}]}}`).covered()
	require.NoError(t, err)
	require.Equal(t, []int64{20, 19}, []int64{cosmos, eth})
	cosmos, eth, err = answer(`{"result":{"coverage":[],"evm_coverage":[]}}`).covered()
	require.NoError(t, err)
	require.Zero(t, cosmos+eth)
	_, _, err = answer(`{"error":{"code":1}}`).covered()
	require.Error(t, err)
}

func TestTipReportFailsOnShortAnswersAndOnTooLittleToSee(t *testing.T) {
	counts := func(kind string, telling int) map[string]*tipCount {
		all := make(map[string]*tipCount)
		for _, method := range tipMethods {
			all[method+" H"] = &tipCount{map[string]int{kind: 5}, telling}
		}
		return all
	}
	for _, kind := range []string{complete, refused, declared, behind} {
		require.NoError(t, tipReport(counts(kind, tipLeast)))
	}
	for _, kind := range []string{short, wrong} {
		require.ErrorContains(t, tipReport(counts(kind, tipLeast)), "20 answers about the newest blocks are short or wrong")
	}
	require.ErrorContains(t, tipReport(counts(complete, tipLeast-1)), "send transactions meanwhile")
	require.Error(t, tipReport(nil))
}

func TestCursorsDoNotCountInATipAnswer(t *testing.T) {
	reply := func(text string) Response {
		var body any
		require.NoError(t, json.NewDecoder(strings.NewReader(text)).Decode(&body))
		return Response{Status: 200, Body: body}
	}
	a := reply(`{"result":{"events":[1],"next_cursor":"a"}}`)
	require.True(t, sameAnswer(a, reply(`{"result":{"events":[1],"next_cursor":"b"}}`)))
	require.False(t, sameAnswer(a, reply(`{"result":{"events":[2],"next_cursor":"a"}}`)))
	require.Contains(t, a.Body.(map[string]any)["result"], "next_cursor", "the reply itself is unchanged")
}
