package nutil

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckLocalBlockchainStatus(t *testing.T) {
	serve := func(status int, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			fmt.Fprint(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv.URL + "/status"
	}
	status := func(chainID string) string {
		return fmt.Sprintf(`{"result":{"node_info":{"network":%q}}}`, chainID)
	}

	require.NoError(t, checkLocalBlockchainStatus(serve(http.StatusOK, status(LocalnetChainID))))

	err := checkLocalBlockchainStatus(serve(http.StatusOK, status("cataclysm-1")))
	require.ErrorContains(t, err, `runs chain "cataclysm-1", not the localnet "nibiru-localnet-0"`)

	err = checkLocalBlockchainStatus(serve(http.StatusOK, "<html>not a node</html>"))
	require.ErrorContains(t, err, "failed to decode /status response")

	err = checkLocalBlockchainStatus(serve(http.StatusNotFound, ""))
	require.ErrorContains(t, err, "unexpected status code")
}
