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
// test proves the node accepts every case and that the fixture lists the
// subscribe arguments the routes declare, and the proxy's test proves it
// forwards every case unchanged.
func TestCosmoguardSubscribeContract(t *testing.T) {
	const fixture = "../../../lib/cosmoguard/pkg/cosmoguard/testdata/nibiru_subscribe_params.json"
	raw, err := os.ReadFile(fixture)
	require.NoError(t, err)
	var contract struct {
		ArgNames []string `json:"arg_names"`
		Cases    []struct {
			Query  *string         `json:"query"`
			Filter json.RawMessage `json:"filter"`
			Slim   bool            `json:"slim"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &contract))
	require.NotEmpty(t, contract.Cases)

	// A new subscribe argument must be added to the fixture, which makes
	// the proxy's test run against it.
	routes := (&Environment{}).GetRoutes()
	for _, method := range []string{"subscribe", "unsubscribe"} {
		require.Equal(t, strings.Join(contract.ArgNames, ","), routes[method].ArgNames(), method)
	}

	for _, c := range contract.Cases {
		for _, unsubscribe := range []bool{false, true} {
			_, err := subscriptionQuery(c.Query, c.Filter, c.Slim, unsubscribe)
			require.NoError(t, err, "filter=%s slim=%v", c.Filter, c.Slim)
		}
	}
}
