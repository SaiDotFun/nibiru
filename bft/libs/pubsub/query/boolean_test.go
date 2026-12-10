package query_test

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query/syntax"
)

func TestBooleanQueries(t *testing.T) {
	events := map[string][]string{
		"tm.event": {"Tx"},
		"a.x":      {"1", "2"},
		"b.y":      {"3"},
		"OR.key":   {"present"},
	}
	for _, tc := range []struct {
		input     string
		canonical string
		match     bool
	}{
		{"a.x='1' OR b.y='2' AND c.z EXISTS", "a.x = '1' OR b.y = '2' AND c.z EXISTS", true},
		{"(a.x='1' OR b.y='2')AND c.z EXISTS", "(a.x = '1' OR b.y = '2') AND c.z EXISTS", false},
		{"a.x='0' OR b.y='3'", "a.x = '0' OR b.y = '3'", true},
		{"a.x='0' OR a.x='2'", "a.x = '0' OR a.x = '2'", true},
		{"tm.event='Tx' AND (a.x='1' OR b.y='2')", "tm.event = 'Tx' AND (a.x = '1' OR b.y = '2')", true},
		{"tm.event='NewBlock' AND (a.x='1' OR b.y='3')", "tm.event = 'NewBlock' AND (a.x = '1' OR b.y = '3')", false},
		{"((a.x='1') AND (b.y='3' AND tm.event='Tx'))", "a.x = '1' AND b.y = '3' AND tm.event = 'Tx'", true},
		{"a.x='0' OR (b.y='2' OR OR EXISTS)", "a.x = '0' OR b.y = '2' OR OR EXISTS", true},
		{"a.x='1' AND ((b.y='3' OR c.z EXISTS) AND OR EXISTS)", "a.x = '1' AND (b.y = '3' OR c.z EXISTS) AND OR EXISTS", true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			q, err := query.New(tc.input)
			require.NoError(t, err)
			require.Equal(t, tc.canonical, q.String())
			got, err := q.Matches(events)
			require.NoError(t, err)
			require.Equal(t, tc.match, got)
		})
	}
}

func TestQueryGrammarLimits(t *testing.T) {
	nested := func(depth int) string {
		return strings.Repeat("(", depth) + "a EXISTS" + strings.Repeat(")", depth)
	}
	conditions := func(count int) string {
		return strings.Repeat("a EXISTS AND ", count-1) + "a EXISTS"
	}
	for _, input := range []string{nested(8), conditions(32)} {
		_, err := query.New(input)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		input string
		want  error
	}{
		{nested(9), syntax.ErrNestingDepth},
		{conditions(32) + " OR b EXISTS", syntax.ErrConditionCount},
	} {
		_, err := query.New(tc.input)
		require.ErrorIs(t, err, tc.want)
	}
	for _, input := range []string{"(a EXISTS", "a EXISTS)", "a EXISTS OR", "()", "(a EXISTS OR)"} {
		_, err := query.New(input)
		require.Error(t, err, "accepted %q", input)
	}
}

func TestConjunctionSyntax(t *testing.T) {
	q := query.MustCompile("(a EXISTS AND (b = '2'))")
	predicates, err := q.Syntax()
	require.NoError(t, err)
	require.Len(t, predicates, 2)
	require.Equal(t, "a EXISTS AND b = '2'", predicates.String())

	q = query.MustCompile("a EXISTS AND (b EXISTS OR c EXISTS)")
	_, err = q.Syntax()
	require.ErrorIs(t, err, query.ErrUnsupportedOR)
	_, err = q.Conditions()
	require.ErrorIs(t, err, query.ErrUnsupportedOR)
	_, err = q.ConditionsWithExactDecimals()
	require.ErrorIs(t, err, query.ErrUnsupportedOR)
}

func TestBooleanQueriesMatchDNF(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	atoms := []string{"a.x = '1'", "a.x = '2'", "b.y = 3", "c.z EXISTS"}
	var generate func(depth int) (string, []string)
	generate = func(depth int) (string, []string) {
		if depth == 0 || rng.Intn(4) == 0 {
			atom := atoms[rng.Intn(len(atoms))]
			return atom, []string{atom}
		}
		left, leftDNF := generate(depth - 1)
		right, rightDNF := generate(depth - 1)
		if rng.Intn(2) == 0 {
			return "(" + left + " OR " + right + ")", append(leftDNF, rightDNF...)
		}
		var dnf []string
		for _, a := range leftDNF {
			for _, b := range rightDNF {
				dnf = append(dnf, a+" AND "+b)
			}
		}
		return "(" + left + " AND " + right + ")", dnf
	}
	for range 200 {
		input, dnf := generate(4)
		q := query.MustCompile(input)
		disjuncts := make([]*query.Query, len(dnf))
		for i, disjunct := range dnf {
			disjuncts[i] = query.MustCompile(disjunct)
		}
		// Exercise every assignment of the four predicate results per tree.
		for mask := range 1 << len(atoms) {
			events := make(map[string][]string)
			if mask&1 != 0 {
				events["a.x"] = append(events["a.x"], "1")
			}
			if mask&2 != 0 {
				events["a.x"] = append(events["a.x"], "2")
			}
			if mask&4 != 0 {
				events["b.y"] = []string{"3"}
			}
			if mask&8 != 0 {
				events["c.z"] = []string{"present"}
			}
			want := false
			for _, disjunct := range disjuncts {
				ok, err := disjunct.Matches(events)
				require.NoError(t, err)
				want = want || ok
			}
			got, err := q.Matches(events)
			require.NoError(t, err)
			require.Equal(t, want, got, "%s with events %v", input, events)
		}
	}
}
