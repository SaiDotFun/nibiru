package cosmoguard

import (
	"os"
	"testing"

	"gotest.tools/assert"
)

// testdata/nibiru_subscribe_params.json lists named params that Nibiru's
// node accepts for subscribe and unsubscribe; the node's own test,
// bft/rpc/core/cosmoguard_contract_test.go, checks that. Here equivalent
// requests must share a key and forward the same canonical params.
func TestNibiruSubscribeContract(t *testing.T) {
	raw, err := os.ReadFile("testdata/nibiru_subscribe_params.json")
	assert.NilError(t, err)
	var contract struct {
		ArgNames   []string           `json:"arg_names"`
		Cases      []map[string]any   `json:"cases"`
		Equivalent [][]map[string]any `json:"equivalent"`
		Positional []struct {
			Client []any `json:"client"`
			Node   []any `json:"node"`
		} `json:"positional"`
	}
	assert.NilError(t, json.Unmarshal(raw, &contract))
	assert.Assert(t, len(contract.Cases) > 0)

	known := map[string]bool{"query": true, "filter": true, "slim": true}
	for _, name := range contract.ArgNames {
		assert.Assert(t, known[name], "the node added subscribe argument %q; teach getSubscriptionParam about it", name)
	}

	keys := map[string]bool{}
	for _, params := range contract.Cases {
		for _, method := range []string{methodSubscribeCosmos, methodUnsubscribeCosmos} {
			key, err := getSubscriptionParam(&JsonRpcMsg{Method: method, Params: params})
			assert.NilError(t, err, "%v", params)
			keys[key] = true

			rebuilt := cosmosSubscribeParams(key)
			if query, plain := params["query"].(string); plain && len(params) == 1 {
				assert.DeepEqual(t, rebuilt, any([]any{query}))
			} else {
				assert.DeepEqual(t, rebuilt, any(params))
			}
		}
	}
	assert.Equal(t, len(keys), len(contract.Cases), "distinct requests must get distinct keys")
	t.Run("positional trailing arguments", func(t *testing.T) {
		assert.Assert(t, len(contract.Positional) > 0)
		for _, tc := range contract.Positional {
			assert.Equal(t, len(tc.Node), 1)
			for _, method := range []string{methodSubscribeCosmos, methodUnsubscribeCosmos} {
				key, err := getSubscriptionParam(&JsonRpcMsg{Method: method, Params: tc.Client})
				assert.NilError(t, err, "%s %v", method, tc.Client)
				assert.Equal(t, key, tc.Node[0].(string))
				assert.DeepEqual(t, cosmosSubscribeParams(key), any(tc.Node))
			}
		}
	})
	for _, group := range contract.Equivalent {
		assert.Assert(t, len(group) >= 2)
		want, err := getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeCosmos, Params: group[0]})
		assert.NilError(t, err)
		var canonical any = group[0]
		if query, plain := group[0]["query"].(string); plain && len(group[0]) == 1 {
			canonical = []any{query}
		}
		assert.DeepEqual(t, cosmosSubscribeParams(want), canonical)
		for _, params := range group {
			for _, method := range []string{methodSubscribeCosmos, methodUnsubscribeCosmos} {
				got, err := getSubscriptionParam(&JsonRpcMsg{Method: method, Params: params})
				assert.NilError(t, err)
				assert.Equal(t, got, want, "%s %v", method, params)
			}
		}
	}
}
