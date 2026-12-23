package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func newJudge(node server) *tipJudge { return &tipJudge{node, make(map[string]Response)} }

// The node was at height 40 when the client asked.
func TestTipAnswersAreJudgedByWhatTheyLeaveOut(t *testing.T) {
	const newest = 40
	node := server{cosmos: testServer(t, testNode(t, "", 60), nil)}
	judge := newJudge(node)
	notIndexed := Response{Status: 200, Body: map[string]any{"error": map[string]any{"data": "heights 40..=40 are not indexed"}}}
	otherError := Response{Status: 200, Body: map[string]any{"error": map[string]any{"data": "too many searches"}}}

	for _, method := range []string{"tx_search", "block_search", "event_search"} {
		missing := short
		if method == "event_search" {
			missing = declared
		}
		for _, bound := range []int64{newest, newest + 1} {
			a := tipAnswer{method: method, newest: newest, bound: bound}
			expect := func(want string) {
				t.Helper()
				kind, telling, err := judge.judge(a)
				require.NoError(t, err)
				require.Equal(t, want, kind, "%s up to %d", method, bound)
				require.True(t, telling, "every block of this chain near %d has transactions", newest)
			}
			for upper := a.low(); upper <= bound; upper++ {
				var err error
				a.reply, err = node.upTo(method, a.low(), upper)
				require.NoError(t, err)
				if upper < newest {
					expect(missing)
				} else {
					expect(complete)
				}
			}
			a.reply = notIndexed
			expect(refused)
			a.reply = otherError
			expect(wrong)
			// The end is there and something before it is not.
			var err error
			a.reply, err = node.upTo(method, a.low()+1, bound)
			require.NoError(t, err)
			expect(wrong)
		}
	}
}

func TestTipSeesMissingLogs(t *testing.T) {
	node := server{eth: fakeEth(t, nil)} // logs in blocks 2 and 5
	judge := newJudge(node)
	for _, test := range []struct {
		newest, bound, upper int64
		kind                 string
		telling              bool
	}{
		{5, 5, 5, complete, true},
		{5, 5, 4, short, true},
		{5, 6, 5, complete, true},
		{5, 6, 4, short, true},
		{4, 5, 4, complete, false},
		{4, 5, 5, complete, false},
		{6, 6, 5, complete, false},
		{2, 2, 1, short, true},
	} {
		a := tipAnswer{method: "eth_getLogs", newest: test.newest, bound: test.bound}
		var err error
		a.reply, err = node.upTo(a.method, a.low(), test.upper)
		require.NoError(t, err)
		kind, telling, err := judge.judge(a)
		require.NoError(t, err)
		require.Equal(t, test.kind, kind, "%+v", test)
		require.Equal(t, test.telling, telling, "%+v", test)
	}
}

func TestTipReportFailsOnShortAnswersAndOnTooLittleToSee(t *testing.T) {
	counts := func(kind string, telling int) map[string]*tipCount {
		all := make(map[string]*tipCount)
		for _, method := range tipMethods {
			all[method+" H"] = &tipCount{map[string]int{kind: 5}, telling}
		}
		return all
	}
	for _, kind := range []string{complete, refused, declared} {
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
