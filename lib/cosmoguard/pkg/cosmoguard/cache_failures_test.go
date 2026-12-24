package cosmoguard

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/SaiDotFun/nibiru/lib/cosmoguard/v6/pkg/cache"
)

func TestJSONRPCFailureCachePolicy(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		code       int
		message    string
		cacheError bool
		class      string
		store      bool
	}{
		{name: "revert", code: -32000, message: "execution reverted", store: true},
		{name: "revert with reason", code: -32000, message: `execution reverted with reason "Not authorized"`, store: true},
		{name: "geth revert with reason", code: 3, message: "execution reverted: Not authorized", store: true},
		{name: "out of gas", code: -32000, message: "rpc error: code = Internal desc = out of gas"},
		{name: "out of gas with uniform RPC config", code: -32000, message: "rpc error: code = Internal desc = out of gas", class: "node-config", store: true},
		{name: "invalid opcode", code: -32000, message: "rpc error: code = Internal desc = invalid opcode: INVALID"},
		{name: "invalid opcode with uniform RPC config", code: -32000, message: "rpc error: code = Internal desc = invalid opcode: INVALID", class: "node-config"},
		{name: "invalid parameters", code: -32602, message: "invalid argument 0"},
		{name: "invalid parameters with uniform RPC config", code: -32602, message: "invalid argument 0", class: "node-config"},
		{name: "unknown method", code: -32601, message: "the method eth_unknown does not exist/is not available"},
		{name: "unknown method with uniform RPC config", code: -32601, message: "the method eth_unknown does not exist/is not available", class: "node-config"},
		{name: "pruned state at fixed height", code: -32000, message: "couldn't fetch balance. Node state is pruned"},
		{name: "node execution timeout", code: -32000, message: "rpc error: code = DeadlineExceeded desc = context deadline exceeded"},
		{name: "node request timeout", code: -32002, message: "request timed out"},
		{name: "node bad gateway", status: 502, code: -32603, message: "upstream error"},
		{name: "node unavailable", status: 503, code: -32602, message: "invalid argument 0"},
		{name: "node unavailable with legacy enabled", status: 503, code: -32603, message: "upstream error", cacheError: true, store: true},
		{name: "recent header missing", code: -32000, message: "header not found"},
		{name: "recent block missing", code: -32000, message: "block not found"},
		{name: "node syncing", code: -32000, message: "node is syncing"},
		{name: "rate limit", status: 429, code: -32602, message: "invalid argument 0"},
		{name: "node capacity", code: -32005, message: "query capacity exhausted"},
		{name: "generic internal error", code: -32603, message: "internal error"},
		{name: "legacy caches node conditions", code: -32000, message: "header not found", cacheError: true, store: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range []string{"coalesced", "streamed", "batch"} {
				t.Run(mode, func(t *testing.T) {
					ruleCache := &RuleCache{Enable: true, TTL: time.Minute, CacheErrorClass: deterministicCacheError}
					if tt.class != "" {
						ruleCache.CacheErrorClass = tt.class
					}
					if tt.cacheError {
						ruleCache.CacheError = true
						ruleCache.CacheEmptyResult = true
						ruleCache.CacheErrorClass = ""
					}
					if mode == "streamed" {
						off := false
						ruleCache.Coalesce = &off
					}
					h, p, hits := newFailureProxy(t, ruleCache, &CacheGlobalConfig{}, nil, func(w http.ResponseWriter, r *http.Request) {
						b, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
							return
						}
						req, batch, err := ParseJsonRpcMessage(b)
						if err != nil {
							t.Error(err)
							return
						}
						status := tt.status
						if status == 0 {
							status = http.StatusOK
						}
						w.WriteHeader(status)
						if req != nil {
							fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"error":{"code":%d,"message":%q}}`, req.ID, tt.code, tt.message)
						} else {
							fmt.Fprintf(w, `[{"jsonrpc":"2.0","id":%v,"error":{"code":%d,"message":%q}}]`, batch[0].ID, tt.code, tt.message)
						}
					})
					first := sendCacheFailureRequest(p, mode, 1)
					require.Contains(t, first.Body.String(), tt.message[:min(len(tt.message), 14)])
					req := &JsonRpcMsg{Version: "2.0", Method: "eth_call", Params: []any{map[string]any{}, "0x10"}}
					hash := req.HashWithRule(h.rules[0].Fingerprint)
					if tt.store {
						require.Eventually(t, func() bool {
							_, err := h.cache.Get(t.Context(), hash)
							return err == nil
						}, time.Second, 5*time.Millisecond)
					}
					second := sendCacheFailureRequest(p, mode, 2)
					require.Contains(t, second.Body.String(), `"id":2`)
					if tt.store {
						require.Equal(t, int32(1), hits.Load())
					} else {
						require.Equal(t, int32(2), hits.Load())
						_, err := h.cache.Get(t.Context(), hash)
						require.ErrorIs(t, err, cache.ErrNotFound)
					}
				})
			}
		})
	}
}

func TestCacheTimeoutCooldown(t *testing.T) {
	for _, signal := range []string{"foreground deadline", "response header timeout", "upstream 504", "node execution timeout", "node request timeout", "upstream 503", "connection refused"} {
		for _, route := range []string{"rest", "rpc uri", "jsonrpc"} {
			if route != "jsonrpc" && strings.HasPrefix(signal, "node ") {
				continue
			}
			t.Run(signal+"/"+route, func(t *testing.T) {
				const ttl = 2 * time.Second
				ruleCache := &RuleCache{Enable: true, TTL: time.Minute, TimeoutCooldown: ttl, StaleWhileRevalidate: time.Minute}
				global := &CacheGlobalConfig{HTTPForegroundFetchTimeout: time.Second}
				var server *ServerConfig
				if signal == "foreground deadline" {
					global.HTTPForegroundFetchTimeout = 75 * time.Millisecond
				}
				if signal == "response header timeout" {
					server = &ServerConfig{WriteTimeout: 75 * time.Millisecond}
				}
				var recovered atomic.Bool
				var upstream http.HandlerFunc = func(w http.ResponseWriter, r *http.Request) {
					if recovered.Load() {
						w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":"healthy"}`))
						return
					}
					switch signal {
					case "foreground deadline", "response header timeout":
						// Read the body so the server can detect a disconnected POST.
						_, _ = io.Copy(io.Discard, r.Body)
						<-r.Context().Done()
					case "upstream 504":
						http.Error(w, "node-side timeout", http.StatusGatewayTimeout)
					case "upstream 503":
						http.Error(w, "node unavailable", http.StatusServiceUnavailable)
					case "node execution timeout":
						w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"rpc error: code = DeadlineExceeded desc = context deadline exceeded"}}`))
					case "node request timeout":
						w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32002,"message":"request timed out"}}`))
					}
				}
				if signal == "connection refused" {
					upstream = nil
				}
				h, p, hits := newFailureProxy(t, ruleCache, global, server, upstream)

				now := time.Now()
				h.now = func() time.Time { return now }
				p.now = h.now
				send := func(id int) *httptest.ResponseRecorder { return sendCacheFailureRequest(p, route, id) }
				first := send(1)
				second := send(2)
				if signal == "connection refused" || signal == "upstream 503" {
					require.Empty(t, first.Header().Get("Retry-After"))
					require.Empty(t, second.Header().Get("Retry-After"))
					require.NotEqual(t, http.StatusGatewayTimeout, second.Code)
					if signal == "upstream 503" {
						require.Equal(t, int32(2), hits.Load())
					}
					return
				}

				for _, response := range []*httptest.ResponseRecorder{first, second} {
					require.Equal(t, http.StatusGatewayTimeout, response.Code)
					require.Equal(t, "2", response.Header().Get("Retry-After"))
					require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
					require.Contains(t, response.Body.String(), cooldownMessage)
				}
				require.Equal(t, int32(1), hits.Load())
				if route == "jsonrpc" {
					require.Contains(t, second.Body.String(), `"id":2`)
					batch := sendCacheFailureRequest(p, "batch", 2)
					require.Equal(t, http.StatusOK, batch.Code)
					require.Contains(t, batch.Body.String(), `"id":2`)
					require.Equal(t, int32(1), hits.Load())
					req := &JsonRpcMsg{Version: "2.0", Method: "eth_call", Params: []any{map[string]any{}, "0x10"}}
					_, err := h.cache.Get(t.Context(), req.HashWithRule(h.rules[0].Fingerprint))
					require.ErrorIs(t, err, cache.ErrNotFound)
				}

				// Advance the proxy clock past logical expiry. The cache backend
				// can still hold the marker until its physical TTL elapses.
				now = now.Add(ttl)
				recovered.Store(true)
				after := send(3)
				require.Equal(t, http.StatusOK, after.Code)
				require.Empty(t, after.Header().Get("Retry-After"))
				require.Equal(t, int32(2), hits.Load())
			})
		}
	}
}

func newFailureProxy(t *testing.T, ruleCache *RuleCache, global *CacheGlobalConfig, server *ServerConfig, upstream http.HandlerFunc) (*JsonRpcHandler, *HttpProxy, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		upstream(w, r)
	}))
	t.Cleanup(srv.Close)
	if upstream == nil {
		srv.Close()
	}
	h := newJSONCacheHandler(t, &JsonRpcRule{Action: RuleActionAllow, Methods: []string{"eth_call"}, Cache: ruleCache})
	h.cacheConfig = global
	p := newHardeningProxy(t, []NodeConfig{{LcdURL: srv.URL}}, WithCacheConfig[HttpProxyOptions](global),
		WithServerConfig[HttpProxyOptions](server), WithEndpointHandler[HttpProxyOptions]([]Endpoint{{Method: http.MethodPost, Path: "/"}}, h))
	rule := &HttpRule{Action: RuleActionAllow, Paths: []string{"/tx_search", "/cosmos/tx/v1beta1/txs"}, Cache: &RuleCache{
		Enable: true, TTL: ruleCache.TTL, CacheError: ruleCache.CacheError, TimeoutCooldown: ruleCache.TimeoutCooldown,
	}}
	require.NoError(t, rule.Compile())
	p.SetRules([]*HttpRule{rule}, RuleActionAllow)
	return h, p, &hits
}

func sendCacheFailureRequest(p *HttpProxy, mode string, id int) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	switch mode {
	case "rest":
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/cosmos/tx/v1beta1/txs", nil))
	case "rpc uri":
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tx_search", nil))
	default:
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"eth_call","params":[{},"0x10"]}`, id)
		if mode == "batch" {
			body = "[" + body + "]"
		}
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	}
	return rec
}

func TestRuleFailureCacheValidationAndFingerprint(t *testing.T) {
	tests := []struct {
		name  string
		cache RuleCache
		valid bool
	}{
		{name: "deterministic", cache: RuleCache{Enable: true, CacheErrorClass: deterministicCacheError}, valid: true},
		{name: "unknown class", cache: RuleCache{Enable: true, CacheErrorClass: "transient"}},
		{name: "legacy conflict", cache: RuleCache{Enable: true, CacheErrorClass: deterministicCacheError, CacheError: true}},
		{name: "cooldown", cache: RuleCache{Enable: true, TimeoutCooldown: time.Second}, valid: true},
		{name: "negative cooldown", cache: RuleCache{Enable: true, TimeoutCooldown: -time.Second}},
		{name: "cache disabled", cache: RuleCache{TimeoutCooldown: time.Second}},
	}
	rule := &JsonRpcRule{Action: RuleActionAllow, Methods: []string{"eth_call"}, Cache: &RuleCache{Enable: true}}
	require.NoError(t, rule.Compile())
	initial := rule.Fingerprint
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule.Cache = &tt.cache
			if tt.valid {
				require.NoError(t, rule.Compile())
				require.NotEqual(t, initial, rule.Fingerprint)
			} else {
				require.Error(t, rule.Compile())
			}
		})
	}
}

func TestCachedAnswerWinsOverCooldown(t *testing.T) {
	h, p, hits := newFailureProxy(t, &RuleCache{Enable: true, TTL: time.Minute, TimeoutCooldown: time.Minute}, &CacheGlobalConfig{}, nil,
		func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unexpected upstream request", http.StatusInternalServerError)
		})
	until := time.Now().Add(time.Minute)
	rpc := &JsonRpcMsg{Version: "2.0", Method: "eth_call", Params: []any{map[string]any{}, "0x10"}}
	rpcKey := rpc.HashWithRule(h.rules[0].Fingerprint)
	require.NoError(t, h.cache.Set(t.Context(), jsonRPCCooldownKey(rpcKey), &JsonRpcMsg{CooldownUntil: until}, time.Minute))
	require.NoError(t, h.cache.Set(t.Context(), rpcKey, WithResult(rpc, "cached answer"), time.Minute))

	req := httptest.NewRequest(http.MethodGet, "/tx_search", nil)
	rule := p.rules[0]
	httpKey, err := p.getRequestHash(req, rule.Fingerprint, rule.Cache.EffectiveHTTPKeyMetadata())
	require.NoError(t, err)
	require.NoError(t, p.cache.Set(t.Context(), httpCooldownKey(httpKey), CachedResponse{CooldownUntil: until}, time.Minute))
	require.NoError(t, p.cache.Set(t.Context(), httpKey, CachedResponse{StatusCode: 200, Data: []byte("cached answer")}, time.Minute))

	for _, mode := range []string{"rpc uri", "jsonrpc", "batch"} {
		t.Run(mode, func(t *testing.T) {
			res := sendCacheFailureRequest(p, mode, 8)
			require.Equal(t, http.StatusOK, res.Code)
			require.Contains(t, res.Body.String(), "cached answer")
			require.Empty(t, res.Header().Get("Retry-After"))
		})
	}
	require.Zero(t, hits.Load())

	t.Run("HTTP flight recheck", func(t *testing.T) {
		res, ok := p.recentHTTPResponse(req, httpKey, rule.Cache)
		require.True(t, ok)
		require.NotNil(t, res.Cached)
		require.Equal(t, "cached answer", string(res.Cached.Data))
	})
	t.Run("JSON-RPC flight recheck", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		res, ok := h.recentSingleResponse(req, rpcKey, h.rules[0].Cache)
		require.True(t, ok)
		require.NotNil(t, res.Cached)
		require.JSONEq(t, `"cached answer"`, string(res.Cached.Result))
	})
}

func TestExpiredCooldownFlightRetries(t *testing.T) {
	for _, mode := range []string{"rpc uri", "jsonrpc"} {
		t.Run(mode, func(t *testing.T) {
			h, p, hits := newFailureProxy(t, &RuleCache{Enable: true, TTL: time.Minute, TimeoutCooldown: time.Minute}, &CacheGlobalConfig{}, nil,
				func(w http.ResponseWriter, _ *http.Request) {
					w.Write([]byte(`{"jsonrpc":"2.0","id":8,"result":"recovered"}`))
				})

			synctest.Test(t, func(t *testing.T) {
				expired := time.Now().Add(-time.Second)
				release := make(chan struct{})
				if mode == "jsonrpc" {
					rpc := &JsonRpcMsg{Version: "2.0", Method: "eth_call", Params: []any{map[string]any{}, "0x10"}}
					key := strconv.FormatUint(rpc.HashWithRule(h.rules[0].Fingerprint), 16)
					h.sf.g.DoChan(key, func() (any, error) {
						<-release
						return bufferedJsonRpcResponse{CooldownUntil: expired, Owner: &jsonRpcResponseOwner{}}, nil
					})
				} else {
					rule := p.rules[0]
					req := httptest.NewRequest(http.MethodGet, "/tx_search", nil)
					key, err := p.getRequestHash(req, rule.Fingerprint, rule.Cache.EffectiveHTTPKeyMetadata())
					require.NoError(t, err)
					p.sf.g.DoChan(key, func() (any, error) {
						<-release
						return bufferedUpstreamResponse{CooldownUntil: expired, Owner: &responseOwner{}}, nil
					})
				}
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- sendCacheFailureRequest(p, mode, 8) }()
				synctest.Wait()
				close(release)
				res := <-done
				p.pool.transport.CloseIdleConnections()
				require.Equal(t, http.StatusOK, res.Code)
				require.Contains(t, res.Body.String(), "recovered")
				require.Empty(t, res.Header().Get("Retry-After"))
				require.Equal(t, int32(1), hits.Load())
			})
		})
	}
}

func TestBatchItemTimeoutStartsCooldown(t *testing.T) {
	var timedOut, siblings atomic.Int32
	h, p, _ := newFailureProxy(t, &RuleCache{Enable: true, TTL: time.Minute, TimeoutCooldown: 10 * time.Second}, &CacheGlobalConfig{}, nil,
		func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			_, batch, err := ParseJsonRpcRequest(b)
			if err != nil {
				t.Error(err)
				return
			}
			var replies JsonRpcMsgs
			for _, req := range batch {
				if req.Params.([]any)[1] == "0x10" {
					timedOut.Add(1)
					replies = append(replies, ErrorResponse(req, -32000, "rpc error: code = DeadlineExceeded desc = context deadline exceeded", nil))
				} else {
					siblings.Add(1)
					replies = append(replies, WithResult(req, "upstream success"))
				}
			}
			body, err := replies.Marshal()
			if err != nil {
				t.Error(err)
				return
			}
			w.Write(body)
		})
	send := func(siblingBlock string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		body := fmt.Sprintf(`[{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{},"0x10"]},{"jsonrpc":"2.0","id":2,"method":"eth_call","params":[{},%q]}]`, siblingBlock)
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return rec
	}
	first := send("0x11")
	require.Equal(t, http.StatusOK, first.Code)
	require.Contains(t, first.Body.String(), "context deadline exceeded")
	require.Contains(t, first.Body.String(), "upstream success")

	request := &JsonRpcMsg{Method: "eth_call", Params: []any{map[string]any{}, "0x10"}}
	key := jsonRPCCooldownKey(request.HashWithRule(h.rules[0].Fingerprint))
	require.Eventually(t, func() bool {
		_, err := h.cache.Get(t.Context(), key)
		return err == nil
	}, time.Second, 5*time.Millisecond)
	second := send("0x12")
	require.Equal(t, http.StatusOK, second.Code)
	require.Empty(t, second.Header().Get("Retry-After"))
	_, replies, err := ParseJsonRpcMessage(second.Body.Bytes())
	require.NoError(t, err)
	require.Len(t, replies, 2)
	require.Equal(t, int64(1), normalizeJsonRpcID(replies[0].ID))
	require.Equal(t, cooldownRPCCode, replies[0].Error.Code)
	require.Equal(t, cooldownMessage, replies[0].Error.Message)
	require.EqualValues(t, 10, replies[0].Error.Data.(map[string]any)["retryAfter"])
	require.Equal(t, int64(2), normalizeJsonRpcID(replies[1].ID))
	require.JSONEq(t, `"upstream success"`, string(replies[1].Result))
	require.Equal(t, int32(1), timedOut.Load())
	require.Equal(t, int32(2), siblings.Load())
}

func TestCooldownRejectsLegacyErrorCaching(t *testing.T) {
	rule := &RuleCache{Enable: true, CacheError: true, CacheEmptyResult: true, TimeoutCooldown: time.Second}
	httpRule := &HttpRule{Action: RuleActionAllow, Cache: rule}
	rpcRule := &JsonRpcRule{Action: RuleActionAllow, Cache: rule}
	require.ErrorContains(t, httpRule.Compile(), "cache.timeoutCooldown cannot be combined with cache.cacheError")
	require.ErrorContains(t, rpcRule.Compile(), "cache.timeoutCooldown cannot be combined with cache.cacheError")
	rule.CacheError = false
	require.NoError(t, httpRule.Compile())
	require.NoError(t, rpcRule.Compile())
	rule.CacheErrorClass = deterministicCacheError
	require.NoError(t, rpcRule.Compile())
}

func TestConfigRequiresCoalescingForCooldown(t *testing.T) {
	for _, section := range []string{"lcd", "rpc.jsonrpc", "evm.rpc.httpRules"} {
		t.Run(section, func(t *testing.T) {
			off, on := false, true
			rule := &RuleCache{Enable: true, TimeoutCooldown: time.Second}
			cfg := &Config{Cache: CacheGlobalConfig{Coalesce: &off}}
			switch section {
			case "lcd":
				cfg.LCD.Rules = []*HttpRule{{Action: RuleActionAllow, Cache: rule}}
			case "rpc.jsonrpc":
				cfg.RPC.JsonRpc.Rules = []*JsonRpcRule{{Action: RuleActionAllow, Cache: rule}}
			case "evm.rpc.httpRules":
				cfg.EVM.RPC.HttpRules = []*HttpRule{{Action: RuleActionAllow, Cache: rule}}
			}
			require.ErrorContains(t, PrepareConfig(cfg), "cache.timeoutCooldown requires coalescing")
			rule.Coalesce = &on
			require.NoError(t, PrepareConfig(cfg))
			cfg.Cache.Coalesce = &on
			rule.Coalesce = &off
			require.ErrorContains(t, PrepareConfig(cfg), "cache.timeoutCooldown")
		})
	}
}

func TestRetryPoolBodyDeadlineStartsCooldown(t *testing.T) {
	const searchPath = "/tx_search"
	var hits atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != searchPath {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(stub.Close)
	p := newHardeningProxy(t, []NodeConfig{{Name: "first", LcdURL: stub.URL}, {Name: "second", LcdURL: stub.URL}},
		WithCacheConfig[HttpProxyOptions](&CacheGlobalConfig{HTTPForegroundFetchTimeout: 5 * time.Second}),
		WithServerConfig[HttpProxyOptions](&ServerConfig{WriteTimeout: 100 * time.Millisecond}),
		WithUpstreamConfig[HttpProxyOptions](retryUpstreamConfig()))
	rule := &HttpRule{Action: RuleActionAllow, Cache: &RuleCache{Enable: true, TimeoutCooldown: time.Minute}}
	require.NoError(t, rule.Compile())
	p.SetRules([]*HttpRule{rule}, RuleActionDeny)
	frontend := httptest.NewServer(p)
	t.Cleanup(frontend.Close)

	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, frontend.URL+searchPath, nil)
		require.NoError(t, err)
		res, err := frontend.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusGatewayTimeout, res.StatusCode)
		require.NotEmpty(t, res.Header.Get("Retry-After"))
		require.Contains(t, string(body), cooldownMessage)
	}
	require.Equal(t, int32(1), hits.Load())
	for _, node := range p.pool.Upstreams() {
		require.Zero(t, node.inFlight.Load())
	}
}

func TestNodeTimeoutFixtures(t *testing.T) {
	// blockTrace is the error of a block trace that failed at one transaction.
	blockTrace := func(code, cause string) string {
		return fmt.Sprintf(`{"code":-32000,"message":"rpc error: code = %s desc = trace tx error { txhash: 0x%s, blockHeight: 53056013 }: rpc error: code = %s desc = %s"}`,
			code, strings.Repeat("0a", 32), code, cause)
	}
	for _, tc := range []struct {
		name, method, errorJSON string
		cooldown                bool
	}{
		{"BFT search deadline", "tx_search", `{"code":-32603,"message":"Internal error","data":"context deadline exceeded"}`, true},
		{"BFT other internal error", "tx_search", `{"code":-32603,"message":"Internal error","data":"query capacity exhausted"}`, false},
		{"BFT deadline on another method", "status", `{"code":-32603,"message":"Internal error","data":"context deadline exceeded"}`, false},
		{"EVM tracing internal status", "debug_traceCall", `{"code":-32000,"message":"rpc error: code = Internal desc = execution timeout"}`, true},
		{"EVM tracing deadline status", "debug_traceCall", `{"code":-32000,"message":"rpc error: code = DeadlineExceeded desc = execution timeout"}`, true},
		{"EVM tracing text on another method", "eth_call", `{"code":-32000,"message":"rpc error: code = Internal desc = execution timeout"}`, false},
		{"block trace by number, internal status", "debug_traceBlockByNumber", blockTrace("Internal", "execution timeout"), true},
		{"block trace by number, deadline status", "debug_traceBlockByNumber", blockTrace("DeadlineExceeded", "execution timeout"), true},
		{"block trace by hash, internal status", "debug_traceBlockByHash", blockTrace("Internal", "execution timeout"), true},
		{"block trace by hash, deadline status", "debug_traceBlockByHash", blockTrace("DeadlineExceeded", "execution timeout"), true},
		{"block trace with another cause", "debug_traceBlockByNumber", blockTrace("Internal", "out of gas"), false},
		{"block trace with a longer cause", "debug_traceBlockByNumber", blockTrace("Internal", "execution timeout setting is invalid"), false},
		{"block trace text on another method", "debug_traceCall", blockTrace("Internal", "execution timeout"), false},
		{"measured execution deadline", "eth_call", `{"code":-32000,"message":"rpc error: code = DeadlineExceeded desc = context deadline exceeded"}`, true},
		{"measured query capacity", "eth_call", `{"code":-32000,"message":"query capacity exhausted"}`, false},
		{"measured missing header", "eth_call", `{"code":-32000,"message":"header not found"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"error":%s}`, tc.errorJSON)
			msg, _, err := ParseJsonRpcMessage([]byte(wire))
			require.NoError(t, err)
			for _, class := range []string{deterministicCacheError, nodeConfigCacheError} {
				rule := &RuleCache{Enable: true, CacheErrorClass: class}
				require.False(t, rule.cacheJSONRPCMessage(msg), class)
			}
			rule := &RuleCache{Enable: true, TimeoutCooldown: time.Minute, CacheErrorClass: deterministicCacheError}
			h, p, hits := newFailureProxy(t, rule, &CacheGlobalConfig{}, nil, func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, wire)
			})
			rpcRule := &JsonRpcRule{Action: RuleActionAllow, Methods: []string{tc.method}, Cache: rule}
			require.NoError(t, rpcRule.Compile())
			h.SetRules([]*JsonRpcRule{rpcRule}, RuleActionDeny)
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q}`, tc.method)
			for range 2 {
				rec := httptest.NewRecorder()
				p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
				if tc.cooldown {
					require.Equal(t, http.StatusGatewayTimeout, rec.Code)
					require.NotEmpty(t, rec.Header().Get("Retry-After"))
				} else {
					require.Equal(t, http.StatusOK, rec.Code)
					require.Empty(t, rec.Header().Get("Retry-After"))
				}
			}
			if tc.cooldown {
				require.Equal(t, int32(1), hits.Load())
			} else {
				require.Equal(t, int32(2), hits.Load())
			}
		})
	}
}

func TestBatchWideTimeoutDoesNotStartItemCooldown(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		status, code  int
	}{
		{"Geth batch deadline", "request timed out", http.StatusOK, -32002},
		{"transport deadline", "context deadline exceeded", http.StatusGatewayTimeout, -32000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, p, hits := newFailureProxy(t, &RuleCache{Enable: true, TimeoutCooldown: time.Minute}, &CacheGlobalConfig{}, nil,
				func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					single, _, err := ParseJsonRpcRequest(body)
					if err != nil {
						t.Error(err)
						return
					}
					if single == nil {
						w.WriteHeader(tc.status)
						fmt.Fprintf(w, `[{"jsonrpc":"2.0","id":1,"error":{"code":%d,"message":%q}},{"jsonrpc":"2.0","id":2,"error":{"code":%d,"message":%q}}]`, tc.code, tc.message, tc.code, tc.message)
						return
					}
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"result":"healthy sibling"}`, single.ID)
				})
			body := `[{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{},"0x11"]},{"jsonrpc":"2.0","id":2,"method":"eth_call","params":[{},"0x10"]}]`
			batch := httptest.NewRecorder()
			p.ServeHTTP(batch, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
			require.Equal(t, http.StatusOK, batch.Code)
			require.Contains(t, batch.Body.String(), tc.message)

			sibling := sendCacheFailureRequest(p, "jsonrpc", 3)
			require.Equal(t, http.StatusOK, sibling.Code)
			require.Contains(t, sibling.Body.String(), "healthy sibling")
			require.Equal(t, int32(2), hits.Load())
		})
	}
}

// Gate only marker writes and keep the real cache for storage and lookups.
type heldCooldownCache struct {
	cache.Cache[uint64, *JsonRpcMsg]
	started chan struct{}
	release chan struct{}
}

func (c *heldCooldownCache) Set(ctx context.Context, key uint64, msg *JsonRpcMsg, ttl time.Duration) error {
	if !msg.CooldownUntil.IsZero() {
		close(c.started)
		select {
		case <-c.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.Cache.Set(ctx, key, msg, ttl)
}

func TestBatchReplyDoesNotWaitForCooldownWrite(t *testing.T) {
	h, p, _ := newFailureProxy(t, &RuleCache{Enable: true, TimeoutCooldown: time.Minute}, &CacheGlobalConfig{}, nil,
		func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `[{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"context deadline exceeded"}},{"jsonrpc":"2.0","id":2,"result":"healthy sibling"}]`)
		})
	gate := &heldCooldownCache{Cache: h.cache, started: make(chan struct{}), release: make(chan struct{})}
	h.cache = gate
	defer func() {
		select {
		case <-gate.release:
		default:
			close(gate.release)
		}
	}()

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		batch := `[{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{},"0x10"]},{"jsonrpc":"2.0","id":2,"method":"eth_call","params":[{},"0x11"]}]`
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(batch)))
		done <- rec
	}()
	select {
	case <-gate.started:
	case <-time.After(time.Second):
		t.Fatal("batch marker write never started")
	}
	select {
	case reply := <-done:
		require.Equal(t, http.StatusOK, reply.Code)
		require.Contains(t, reply.Body.String(), "healthy sibling")
	case <-time.After(time.Second):
		t.Fatal("batch reply waited for the cooldown write")
	}
	close(gate.release)
	request := &JsonRpcMsg{Method: "eth_call", Params: []any{map[string]any{}, "0x10"}}
	key := jsonRPCCooldownKey(request.HashWithRule(h.rules[0].Fingerprint))
	require.Eventually(t, func() bool {
		_, err := gate.Get(t.Context(), key)
		return err == nil
	}, time.Second, 5*time.Millisecond)
}
