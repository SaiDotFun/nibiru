package query_test

import (
	"reflect"
	"testing"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query/syntax"
)

// FuzzPubsubQuery checks that a compiled query prints to a string that
// parses back into the same expression.
func FuzzPubsubQuery(f *testing.F) {
	f.Fuzz(func(t *testing.T, data string) {
		ast, err := syntax.Parse(data)
		if err != nil {
			return
		}
		q, err := query.Compile(ast)
		if err != nil {
			t.Fatalf("compile %q: %v", data, err)
		}
		printed := q.String()
		roundTrip, err := syntax.Parse(printed)
		if err != nil {
			t.Fatalf("reparse %q (from %q): %v", printed, data, err)
		}
		if !reflect.DeepEqual(ast, roundTrip) || roundTrip.String() != printed {
			t.Fatalf("query changed on reparse: %q -> %q -> %q", data, printed, roundTrip)
		}
	})
}
