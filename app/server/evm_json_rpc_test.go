package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	srvconfig "github.com/NibiruChain/nibiru/v2/app/server/config"
)

func TestEVMRPCBatchLimits(t *testing.T) {
	const one = `{"jsonrpc":"2.0","method":"rpc_modules","id":1}`
	const two = `{"jsonrpc":"2.0","method":"rpc_modules","id":2}`
	for _, tc := range []struct {
		name string
		cfg  srvconfig.JSONRPCConfig
		body string
		want string
	}{
		{"within request limit", srvconfig.JSONRPCConfig{BatchRequestLimit: 1}, "[" + one + "]", `"result"`},
		{"over request limit", srvconfig.JSONRPCConfig{BatchRequestLimit: 1}, "[" + one + "," + two + "]", "batch too large"},
		{"over response limit", srvconfig.JSONRPCConfig{BatchResponseMaxSize: 1}, "[" + one + "," + two + "]", "response too large"},
		{"single request", srvconfig.JSONRPCConfig{BatchResponseMaxSize: 1}, one, `"result"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newEVMRPCServer(tc.cfg)
			t.Cleanup(s.Stop)
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			s.ServeHTTP(res, req)
			require.Equal(t, http.StatusOK, res.Code)
			require.Contains(t, res.Body.String(), tc.want)
		})
	}
}

func TestEVMRPCBatchConfigTOML(t *testing.T) {
	for _, tc := range []struct {
		name           string
		settings       string
		items          int
		bytes          int
		effectiveItems int
	}{
		{"legacy", "enable = true\n", srvconfig.DefaultJSONRPCBatchRequestLimit, srvconfig.DefaultJSONRPCBatchResponseMaxSize, srvconfig.DefaultJSONRPCBatchRequestLimit},
		{"zero", "batch-request-limit = 0\nbatch-response-max-size = 0\n", 0, 0, srvconfig.DefaultJSONRPCBatchRequestLimit},
		{"overrides", "batch-request-limit = 50\nbatch-response-max-size = 1000\n", 50, 1000, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := viper.New()
			v.SetConfigType("toml")
			require.NoError(t, v.ReadConfig(strings.NewReader("[json-rpc]\n"+tc.settings)))
			cfg, err := srvconfig.GetConfig(v)
			require.NoError(t, err)
			require.NoError(t, cfg.JSONRPC.Validate())
			require.Equal(t, tc.items, cfg.JSONRPC.BatchRequestLimit)
			require.Equal(t, tc.bytes, cfg.JSONRPC.BatchResponseMaxSize)
			require.Equal(t, tc.effectiveItems, cfg.JSONRPC.BatchItemLimit())
		})
	}
}
