package cosmoguard

import (
	"testing"

	"gotest.tools/assert"
)

func TestEthSubscribeForwardsFiltersAndKeysOnCompleteParams(t *testing.T) {
	protocol := wsProtocolCases()[1]
	broker, manager, backend := newRealManagerBroker(t, protocol, WebSocketLimits{})
	first, _ := newWSCacheClient(t)
	second, _ := newWSCacheClient(t)
	third, _ := newWSCacheClient(t)

	filterA := []any{"logs", map[string]any{
		"address": "0x1111111111111111111111111111111111111111",
		"topics":  []any{"0xaa"},
	}}
	filterB := []any{"logs", map[string]any{"address": "0x2222222222222222222222222222222222222222"}}
	subscribe := func(client *JsonRpcWsClient, id int, params []any) <-chan brokerCallResult {
		return startBrokerCall(broker, client, &JsonRpcMsg{
			Version: jsonRpcVersion, ID: id, Method: methodSubscribeEth, Params: params,
		}, "alice")
	}

	call := subscribe(first, 1, filterA)
	request := mustRecv(t, backend.requests, "first upstream subscribe")
	assert.DeepEqual(t, request.Params, filterA)
	backend.responses <- protocol.subscribeSuccess(request, "a")
	resultA := mustRecv(t, call, "first subscribe")
	assert.NilError(t, resultA.err)

	call = subscribe(second, 2, filterB)
	request = mustRecv(t, backend.requests, "second upstream subscribe")
	assert.DeepEqual(t, request.Params, filterB)
	backend.responses <- protocol.subscribeSuccess(request, "b")
	resultB := mustRecv(t, call, "second subscribe")
	assert.NilError(t, resultB.err)
	assert.Assert(t, string(resultA.response.Result) != string(resultB.response.Result),
		"distinct filters must not share a subscription")

	// Equal to the first filter; the key encoder sorts object keys, so
	// it does not depend on how the client ordered them.
	sameAsA := []any{"logs", map[string]any{
		"topics":  []any{"0xaa"},
		"address": "0x1111111111111111111111111111111111111111",
	}}
	resultC := mustRecv(t, subscribe(third, 3, sameAsA), "equivalent subscribe")
	assert.NilError(t, resultC.err)
	assert.Equal(t, string(resultC.response.Result), string(resultA.response.Result))

	// A reconnect resubmits the complete params.
	replacement, replacementPeer := newWSCacheClient(t)
	setManagerClient(manager, replacement)
	replacementBackend := newControlledWSBackend(manager, replacement, replacementPeer)
	resubmitted := make(chan error, 1)
	go func() { resubmitted <- resubmitManagerSubscriptions(manager, replacement) }()
	seen := map[string]bool{}
	for range 2 {
		request := mustRecv(t, replacementBackend.requests, "resubmitted subscribe")
		key, err := getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeEth, Params: request.Params})
		assert.NilError(t, err)
		seen[key] = true
		replacementBackend.responses <- protocol.subscribeSuccess(request, key)
	}
	assert.NilError(t, mustRecv(t, resubmitted, "resubmit"))
	for _, params := range [][]any{filterA, filterB} {
		key, err := getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeEth, Params: params})
		assert.NilError(t, err)
		assert.Assert(t, seen[key], "resubmit lost filter %s", key)
	}
}

func TestEthSubscribeWithoutOptionsKeepsNameKey(t *testing.T) {
	key, err := getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeEth, Params: []any{"newHeads"}})
	assert.NilError(t, err)
	assert.Equal(t, key, "newHeads")
	assert.DeepEqual(t, ethSubscribeParams(key), []any{"newHeads"})
}

func TestEthSubscribeNameCannotAliasEncodedParams(t *testing.T) {
	filtered := []any{"logs", map[string]any{"address": "0x1"}}
	filteredKey, err := getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeEth, Params: filtered})
	assert.NilError(t, err)
	nameKey, err := getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeEth, Params: []any{filteredKey}})
	assert.NilError(t, err)
	assert.Assert(t, nameKey != filteredKey)
	assert.DeepEqual(t, ethSubscribeParams(nameKey), []any{filteredKey})
}

// Nibiru's structured subscribe takes named params: {"filter": {...}} or
// {"query": "...", "slim": true}. The upstream request must carry the
// complete object, and the object is the subscription key.
func TestCosmosStructuredSubscribeForwardsAndKeysOnCompleteParams(t *testing.T) {
	protocol := wsProtocolCases()[0]
	broker, manager, backend := newRealManagerBroker(t, protocol, WebSocketLimits{})
	first, _ := newWSCacheClient(t)
	second, _ := newWSCacheClient(t)
	third, _ := newWSCacheClient(t)

	filterA := map[string]any{"filter": map[string]any{
		"blocks": true,
		"any":    []any{map[string]any{"type": "wasm-sai/perp/market_order_filled"}},
	}}
	filterB := map[string]any{"filter": map[string]any{
		"any": []any{map[string]any{"type": "wasm-sai/perp/market_order_cancelled"}},
	}}
	subscribe := func(client *JsonRpcWsClient, id int, params map[string]any) <-chan brokerCallResult {
		return startBrokerCall(broker, client, &JsonRpcMsg{
			Version: jsonRpcVersion, ID: id, Method: methodSubscribeCosmos, Params: params,
		}, "alice")
	}

	call := subscribe(first, 1, filterA)
	request := mustRecv(t, backend.requests, "first upstream subscribe")
	assert.DeepEqual(t, request.Params, filterA)
	backend.responses <- protocol.subscribeSuccess(request, "a")
	assert.NilError(t, mustRecv(t, call, "first subscribe").err)

	call = subscribe(second, 2, filterB)
	request = mustRecv(t, backend.requests, "second upstream subscribe")
	assert.DeepEqual(t, request.Params, filterB)
	backend.responses <- protocol.subscribeSuccess(request, "b")
	assert.NilError(t, mustRecv(t, call, "second subscribe").err)

	// Equal to the first filter with its keys in another order: it joins
	// the existing upstream subscription and sends no new request.
	sameAsA := map[string]any{"filter": map[string]any{
		"any":    []any{map[string]any{"type": "wasm-sai/perp/market_order_filled"}},
		"blocks": true,
	}}
	assert.NilError(t, mustRecv(t, subscribe(third, 3, sameAsA), "equivalent subscribe").err)
	keyA, err := getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeCosmos, Params: filterA})
	assert.NilError(t, err)
	id, exists := broker.sm.GetSubscriptionID(keyA)
	assert.Assert(t, exists)
	assert.Equal(t, len(broker.sm.GetSubscriptionClients(id)), 2)

	// A reconnect resubmits the complete params.
	replacement, replacementPeer := newWSCacheClient(t)
	setManagerClient(manager, replacement)
	replacementBackend := newControlledWSBackend(manager, replacement, replacementPeer)
	resubmitted := make(chan error, 1)
	go func() { resubmitted <- resubmitManagerSubscriptions(manager, replacement) }()
	seen := map[string]bool{}
	for range 2 {
		request := mustRecv(t, replacementBackend.requests, "resubmitted subscribe")
		key, err := getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeCosmos, Params: request.Params})
		assert.NilError(t, err)
		seen[key] = true
		replacementBackend.responses <- protocol.subscribeSuccess(request, key)
	}
	assert.NilError(t, mustRecv(t, resubmitted, "resubmit"))
	for _, params := range []map[string]any{filterA, filterB} {
		key, err := getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeCosmos, Params: params})
		assert.NilError(t, err)
		assert.Assert(t, seen[key], "resubmit lost filter %s", key)
	}
}

func TestCosmosSubscribeParamKeys(t *testing.T) {
	key := func(params any) (string, error) {
		return getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeCosmos, Params: params})
	}
	const query = "tm.event='NewBlock'"

	// A plain query keeps the query string as its key in both forms.
	named, err := key(map[string]any{"query": query})
	assert.NilError(t, err)
	assert.Equal(t, named, query)
	positional, err := key([]any{query})
	assert.NilError(t, err)
	assert.Equal(t, positional, query)
	assert.DeepEqual(t, cosmosSubscribeParams(query), any([]any{query}))

	// slim changes what the node sends, so it is a different subscription.
	slim := map[string]any{"query": query, "slim": true}
	slimKey, err := key(slim)
	assert.NilError(t, err)
	assert.Assert(t, slimKey != query)
	assert.DeepEqual(t, cosmosSubscribeParams(slimKey), any(slim))

	// A query that looks like an encoded object cannot alias one.
	filter := map[string]any{"filter": map[string]any{"blocks": true}}
	filterKey, err := key(filter)
	assert.NilError(t, err)
	aliasKey, err := key(map[string]any{"query": filterKey})
	assert.NilError(t, err)
	assert.Assert(t, aliasKey != filterKey)
	assert.DeepEqual(t, cosmosSubscribeParams(aliasKey), any([]any{filterKey}))

	// Neither query nor filter.
	_, err = key(map[string]any{"slim": true})
	assert.ErrorContains(t, err, "bad params for subscribe")
	// eth_subscribe takes positional params only.
	_, err = getSubscriptionParam(&JsonRpcMsg{Method: methodSubscribeEth, Params: filter})
	assert.ErrorContains(t, err, "bad params for subscribe")
}

func TestCosmosPositionalQueryCannotAliasFilter(t *testing.T) {
	const query = `{"filter":{"blocks":true}}`
	for _, method := range []string{methodSubscribeCosmos, methodUnsubscribeCosmos} {
		structured, err := getSubscriptionParam(&JsonRpcMsg{Method: method, Params: map[string]any{
			"filter": map[string]any{"blocks": true},
		}})
		assert.NilError(t, err)
		positional, err := getSubscriptionParam(&JsonRpcMsg{Method: method, Params: []any{query}})
		assert.NilError(t, err)
		assert.Assert(t, positional != structured)
		assert.DeepEqual(t, cosmosSubscribeParams(positional), any([]any{query}))
		withTrailingArgs, err := getSubscriptionParam(&JsonRpcMsg{Method: method, Params: []any{query, nil, true}})
		assert.NilError(t, err)
		assert.Equal(t, withTrailingArgs, positional)
	}
}

func TestCosmosSubscribeDefaultsShareAndUnsubscribe(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		withDefaults, canonical map[string]any
	}{
		{"query", map[string]any{"query": "tm.event='NewBlock'", "slim": false}, map[string]any{"query": "tm.event='NewBlock'"}},
		{"filter", map[string]any{"filter": map[string]any{"blocks": true, "any": []any{}}, "slim": false}, map[string]any{"filter": map[string]any{"blocks": true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protocol := wsProtocolCases()[0]
			broker, _, backend := newRealManagerBroker(t, protocol, WebSocketLimits{})
			first, _ := newWSCacheClient(t)
			second, _ := newWSCacheClient(t)
			call := func(client *JsonRpcWsClient, method string, params any) <-chan brokerCallResult {
				return startBrokerCall(broker, client, &JsonRpcMsg{Version: jsonRpcVersion, ID: 1, Method: method, Params: params}, "alice")
			}
			firstSubscribe := call(first, methodSubscribeCosmos, tc.withDefaults)
			request := mustRecv(t, backend.requests, "upstream subscribe")
			backend.responses <- protocol.subscribeSuccess(request, "")
			assert.Assert(t, mustRecv(t, firstSubscribe, "first subscribe").response.Error == nil)

			secondSubscribe := call(second, methodSubscribeCosmos, tc.canonical)
			select {
			case request := <-backend.requests:
				backend.responses <- providerRejectedResponse(request)
				t.Fatal("equivalent subscription sent another upstream request")
			case result := <-secondSubscribe:
				assert.NilError(t, result.err)
				assert.Assert(t, result.response.Error == nil)
			}
			result := mustRecv(t, call(first, methodUnsubscribeCosmos, tc.canonical), "detach first client")
			assert.Assert(t, result.response.Error == nil)
			last := call(second, methodUnsubscribeCosmos, tc.withDefaults)
			unsub := mustRecv(t, backend.requests, "upstream unsubscribe")
			assert.Equal(t, unsub.Method, methodUnsubscribeCosmos)
			assert.DeepEqual(t, unsub.Params, request.Params)
			backend.responses <- EmptyResult(unsub)
			assert.Assert(t, mustRecv(t, last, "detach last client").response.Error == nil)
		})
	}
}
