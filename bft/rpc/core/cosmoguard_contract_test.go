package core

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The public RPC proxy in lib/cosmoguard is a separate Go module, so it
// cannot import this package. Both sides read one fixture instead: this
// test checks the route arguments and canonical subscription identity.
func TestCosmoguardSubscribeContract(t *testing.T) {
	const fixture = "../../../lib/cosmoguard/pkg/cosmoguard/testdata/nibiru_subscribe_params.json"
	raw, err := os.ReadFile(fixture)
	require.NoError(t, err)
	type params struct {
		Query  *string          `json:"query"`
		Filter *json.RawMessage `json:"filter"`
		Slim   bool             `json:"slim"`
	}
	var contract struct {
		ArgNames   []string   `json:"arg_names"`
		Cases      []params   `json:"cases"`
		Equivalent [][]params `json:"equivalent"`
	}
	require.NoError(t, json.Unmarshal(raw, &contract))
	require.NotEmpty(t, contract.Cases)

	// A new subscribe argument must be added to the fixture, which makes
	// the proxy's test run against it.
	routes := (&Environment{}).GetRoutes()
	for _, method := range []string{"subscribe", "unsubscribe"} {
		require.Equal(t, strings.Join(contract.ArgNames, ","), routes[method].ArgNames(), method)
	}

	checkKey := func(c params) string {
		t.Helper()
		var filter json.RawMessage
		if c.Filter != nil {
			filter = *c.Filter
		}
		subscribe, err := subscriptionQuery(c.Query, filter, c.Slim, false)
		require.NoError(t, err, "%+v", c)
		unsubscribe, err := subscriptionQuery(c.Query, filter, c.Slim, true)
		require.NoError(t, err, "%+v", c)
		require.Equal(t, subscribe.String(), unsubscribe.String())
		return subscribe.String()
	}
	keys := map[string]bool{}
	for _, c := range contract.Cases {
		key := checkKey(c)
		require.False(t, keys[key], "distinct cases share key %q", key)
		keys[key] = true
	}
	for _, group := range contract.Equivalent {
		require.GreaterOrEqual(t, len(group), 2)
		want := checkKey(group[0])
		for _, c := range group[1:] {
			require.Equal(t, want, checkKey(c))
		}
	}
}
