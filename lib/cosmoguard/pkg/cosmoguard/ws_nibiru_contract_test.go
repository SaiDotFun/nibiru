package cosmoguard

import (
	"os"
	"testing"

	"gotest.tools/assert"
)

// The proxy and BFT share a fixture for subscribe and unsubscribe params.
// It records which requests share a proxy key and which only share a BFT key.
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
		ProxyKeyDifferences map[string][]map[string]any `json:"proxy_key_differences"`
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
	assert.Assert(t, len(contract.ProxyKeyDifferences) > 0)
	for name, group := range contract.ProxyKeyDifferences {
		t.Run(name, func(t *testing.T) {
			assert.Assert(t, len(group) >= 2)
			for _, method := range []string{methodSubscribeCosmos, methodUnsubscribeCosmos} {
				keys := map[string]bool{}
				for _, params := range group {
					key, err := getSubscriptionParam(&JsonRpcMsg{Method: method, Params: params})
					assert.NilError(t, err)
					assert.Assert(t, !keys[key], "%s shares a key for %v", method, params)
					keys[key] = true
					assert.DeepEqual(t, cosmosSubscribeParams(key), any(params))

					if query, ok := params["query"].(string); ok {
						for _, plain := range []any{map[string]any{"query": query}, []any{query}} {
							legacyKey, err := getSubscriptionParam(&JsonRpcMsg{Method: method, Params: plain})
							assert.NilError(t, err)
							assert.Equal(t, legacyKey, query)
						}
					}
				}
			}
		})
	}
}
