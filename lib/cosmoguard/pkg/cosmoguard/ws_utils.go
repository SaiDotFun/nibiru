package cosmoguard

import (
	"bytes"
	stdjson "encoding/json"
	"fmt"
	"maps"
	"strings"
)

const (
	methodSubscribeCosmos      = "subscribe"
	methodUnsubscribeCosmos    = "unsubscribe"
	methodUnsubscribeAllCosmos = "unsubscribe_all"
	methodSubscribeEth         = "eth_subscribe"
	methodUnsubscribeEth       = "eth_unsubscribe"
)

func hasSubscriptionMethod(request *JsonRpcMsg) bool {
	if request.Method == methodSubscribeCosmos ||
		request.Method == methodUnsubscribeCosmos ||
		request.Method == methodUnsubscribeAllCosmos ||
		request.Method == methodSubscribeEth ||
		request.Method == methodUnsubscribeEth {
		return true
	}
	return false
}

func getSubscriptionParam(req *JsonRpcMsg) (string, error) {
	if params, ok := req.Params.(map[string]interface{}); ok {
		if req.Method == methodSubscribeEth {
			return "", fmt.Errorf("bad params for subscribe")
		}
		params = maps.Clone(params)
		// BFT's RPC decoder gives absent and null arguments their zero values.
		if params["query"] == nil {
			delete(params, "query")
		}
		if params["filter"] == nil {
			delete(params, "filter")
		}
		if params["slim"] == nil || params["slim"] == false {
			delete(params, "slim")
		}
		query, isQuery := params["query"].(string)
		filter, hasFilter := params["filter"]
		if !isQuery && !hasFilter {
			return "", fmt.Errorf("bad params for subscribe")
		}
		if isQuery && len(params) == 1 {
			return cosmosQueryKey(query)
		}
		if hasFilter {
			params["filter"] = canonicalCosmosFilter(filter)
		}
		return encodeSubscriptionKey(params)
	}

	// Otherwise, get from array of values (Both cosmos and eth)
	params, ok := req.Params.([]interface{})
	if !ok {
		return "", fmt.Errorf("bad params for subscribe")
	}

	// A client-supplied empty params array ({"method":"subscribe","params":[]})
	// would index params[0] out of range and panic the connection handler.
	// Guard it as a malformed request instead.
	if len(params) == 0 {
		return "", fmt.Errorf("missing subscription param")
	}

	query, ok := params[0].(string)

	if !ok {
		return "", fmt.Errorf("bad query format (should be string)")
	}
	if req.Method == methodSubscribeCosmos || req.Method == methodUnsubscribeCosmos {
		if len(params) != 1 {
			return "", fmt.Errorf("expected one positional query")
		}
		return cosmosQueryKey(query)
	}

	// eth_subscribe options (log address/topics filters and the like)
	// follow the subscription name. The whole array is the subscription
	// key so distinct filters get distinct upstream subscriptions; the
	// encoder sorts object keys, so equivalent filters still share one.
	// A bare name starting with "[" is encoded too, so it cannot pass for
	// an encoded array.
	if req.Method == methodSubscribeEth && (len(params) > 1 || strings.HasPrefix(query, "[")) {
		return encodeSubscriptionKey(params)
	}

	return query, nil
}

func encodeSubscriptionKey(params any) (string, error) {
	key, err := json.Marshal(params)
	if err != nil {
		return "", fmt.Errorf("bad subscription params: %w", err)
	}
	return string(key), nil
}

func cosmosQueryKey(query string) (string, error) {
	// Reserve JSON object and array prefixes for encoded params.
	if strings.HasPrefix(query, "{") || strings.HasPrefix(query, "[") {
		return encodeSubscriptionKey([]any{query})
	}
	return query, nil
}

// Mirror the JSON defaults in BFT's eventsearch.LiveFilter.String. Keep
// unrecognized or oversized input intact so the node can validate it.
func canonicalCosmosFilter(input any) any {
	var filter struct {
		Blocks bool `json:"blocks,omitempty"`
		Any    []*struct {
			Type       string   `json:"type,omitempty"`
			Phases     []string `json:"phases,omitempty"`
			Attributes []struct {
				Key          string  `json:"key"`
				Eq           *string `json:"eq,omitempty"`
				JSONStringEq *string `json:"json_string_eq,omitempty"`
				Exists       bool    `json:"exists,omitempty"`
			} `json:"attributes,omitempty"`
		} `json:"any,omitempty"`
	}
	if _, ok := input.(map[string]any); !ok {
		return input
	}
	raw, err := json.Marshal(input)
	if err != nil || len(raw) > 16*1024 {
		return input
	}
	dec := stdjson.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&filter); err != nil {
		return input
	}
	return filter
}

// ethSubscribeParams rebuilds the eth_subscribe params from a key
// produced by getSubscriptionParam.
func ethSubscribeParams(param string) []interface{} {
	if strings.HasPrefix(param, "[") {
		var params []interface{}
		if err := json.Unmarshal([]byte(param), &params); err == nil {
			return params
		}
	}
	return []interface{}{param}
}

// cosmosSubscribeParams rebuilds the subscribe or unsubscribe params from
// a key produced by getSubscriptionParam: the named object for a
// structured subscription, or the positional query string.
func cosmosSubscribeParams(param string) interface{} {
	if strings.HasPrefix(param, "[") {
		return ethSubscribeParams(param)
	}
	if strings.HasPrefix(param, "{") {
		var params map[string]interface{}
		if err := json.Unmarshal([]byte(param), &params); err == nil {
			return params
		}
	}
	return []interface{}{param}
}

func isEthSubscriptionID(params string) bool {
	return strings.HasPrefix(params, "0x")
}
