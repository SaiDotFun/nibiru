package cosmoguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	deterministicCacheError = "deterministic"
	nodeConfigCacheError    = "node-config"
)

func (c *RuleCache) cacheJSONRPCMessage(res *JsonRpcMsg) bool {
	err := res.Error
	if err == nil || c.CacheErrorClass == "" {
		return (err == nil || c.CacheError) && (!res.IsEmptyResult() || c.CacheEmptyResult)
	}
	switch err.Code {
	case 3:
		return err.Message == "execution reverted" || strings.HasPrefix(err.Message, "execution reverted: ")
	case -32000:
		// Nibiru's Backend.DoCall returns NewRevertError or a gRPC
		// Internal status for VM errors. Geth uses -32000 for both.
		msg := err.Message
		switch msg {
		case "execution reverted":
			return true
		case "out of gas", "contract creation code storage out of gas",
			"rpc error: code = Internal desc = out of gas", "rpc error: code = Internal desc = contract creation code storage out of gas":
			return c.CacheErrorClass == nodeConfigCacheError
		}
		return strings.HasPrefix(msg, "execution reverted with reason \"") ||
			strings.HasPrefix(msg, "execution reverted with undecodable reason (raw hex: ")
	default:
		return false
	}
}

func (c *RuleCache) cacheJSONRPCResponse(res *JsonRpcMsg, status int) bool {
	return (status < 500 || (c.CacheErrorClass == "" && c.TimeoutCooldown == 0)) &&
		(status != http.StatusTooManyRequests || c.CacheErrorClass == "") &&
		c.cacheJSONRPCMessage(res)
}

func jsonRPCTimedOut(method string, err *JsonRpcError) bool {
	// Geth emits this error for an entire batch, including calls it never ran.
	return jsonRPCExecutionTimedOut(method, err) ||
		(err != nil && err.Code == -32002 && err.Message == "request timed out")
}

// blockTraceTimeout matches the tracing timeout of one transaction as Nibiru's
// TraceBlock query wraps it, with the transaction hash and block height.
var blockTraceTimeout = regexp.MustCompile(`^rpc error: code = (DeadlineExceeded|Internal) desc = ` +
	`trace tx error \{ txhash: 0x[0-9a-f]{64}, blockHeight: [0-9]+ \}: ` +
	`rpc error: code = (DeadlineExceeded|Internal) desc = execution timeout$`)

func jsonRPCExecutionTimedOut(method string, err *JsonRpcError) bool {
	if err == nil {
		return false
	}
	switch err.Code {
	case -32603:
		// BFT's RPCInternalError puts the tx_search error text in data.
		return method == "tx_search" && err.Message == "Internal error" && err.Data == "context deadline exceeded"
	case -32000:
		switch err.Message {
		case "context deadline exceeded", "rpc error: code = DeadlineExceeded desc = context deadline exceeded":
			return true
		case "rpc error: code = DeadlineExceeded desc = execution timeout", "rpc error: code = Internal desc = execution timeout":
			switch method {
			case "debug_traceCall", "debug_traceTransaction", "debug_traceBlockByNumber", "debug_traceBlockByHash":
				return true
			}
		}
		switch method {
		case "debug_traceBlockByNumber", "debug_traceBlockByHash":
			if blockTraceTimeout.MatchString(err.Message) {
				return true
			}
		}
		if duration, ok := strings.CutPrefix(err.Message, "execution aborted (timeout = "); ok {
			if duration, ok = strings.CutSuffix(duration, ")"); ok {
				_, err := time.ParseDuration(duration)
				return err == nil
			}
		}
	}
	return false
}

type upstreamTimeoutKey struct{}

// Track the last transport error for this fetch. The pool may otherwise
// surface a response-header timeout as a generic 502.
func upstreamFetchTimedOut(w http.ResponseWriter, r *http.Request, fetch http.HandlerFunc, enabled bool) (timedOut bool) {
	if !enabled {
		fetch(w, r)
		return false
	}
	// ReverseProxy aborts if the deadline interrupts a response body copy.
	defer func() {
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler && (timedOut || errors.Is(r.Context().Err(), context.DeadlineExceeded)) {
				timedOut = true
				return
			}
			panic(v)
		}
	}()
	fetch(w, r.WithContext(context.WithValue(r.Context(), upstreamTimeoutKey{}, &timedOut)))
	return timedOut
}

func recordUpstreamTimeout(r *http.Request, err error) {
	if timedOut, ok := r.Context().Value(upstreamTimeoutKey{}).(*bool); ok {
		var netErr net.Error
		*timedOut = errors.As(err, &netErr) && netErr.Timeout()
	}
}

func upstreamTimedOut(r *http.Request, status int) bool {
	return status == http.StatusGatewayTimeout ||
		((status == 0 || status == http.StatusBadGateway) && errors.Is(r.Context().Err(), context.DeadlineExceeded))
}

// Waiters that arrived before a fetch's cooldown expired can still receive
// that fetch's timeout. A later waiter must fetch again after the old flight
// finishes writing its marker. An expired marker alone cannot answer anyone.
func retryExpiredCooldown(until, arrived, now time.Time, fetched bool) bool {
	return !until.IsZero() && !now.Before(until) && (!fetched || !arrived.Before(until))
}

func cooldownSeconds(remaining time.Duration) int64 {
	return int64((remaining-1)/time.Second + 1)
}

func setCooldownHeaders(w http.ResponseWriter, remaining time.Duration) {
	if remaining > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(cooldownSeconds(remaining), 10))
	}
	w.Header().Set("Cache-Control", "no-store")
}

const cooldownMessage = "upstream timeout cooldown"
const cooldownRPCCode = -32002

// Keep markers in the same cache backend as answers under a separate key.
// A concurrent batch or WebSocket answer must not overwrite a marker.
func httpCooldownKey(hash string) string { return "timeout:" + hash }

func jsonRPCCooldownKey(hash uint64) uint64 { return hash ^ 0xbb67ae8584caa73b }
