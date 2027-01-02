package api

import (
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
)

func TestListenBindsBeforeServe(t *testing.T) {
	cfg := *config.DefaultConfig()
	cfg.API.Address = "tcp://127.0.0.1:0"
	srv := New(client.Context{}, log.NewNopLogger())
	require.NoError(t, srv.Listen(cfg))
	addr := srv.listener.Addr().String()

	// The port accepts connections before Serve runs.
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	// A port in use is reported by Listen and by Start.
	cfg.API.Address = "tcp://" + addr
	require.ErrorContains(t, New(client.Context{}, log.NewNopLogger()).Listen(cfg), "failed to listen")
	require.ErrorContains(t, New(client.Context{}, log.NewNopLogger()).Start(cfg), "failed to listen")

	done := make(chan error, 1)
	go func() { done <- srv.Serve(cfg) }()
	httpClient := http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Get("http://" + addr + "/")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.NoError(t, srv.Close())
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Close")
	}
}

func TestCloseBeforeServe(t *testing.T) {
	cfg := *config.DefaultConfig()
	cfg.API.Address = "tcp://127.0.0.1:0"
	srv := New(client.Context{}, log.NewNopLogger())
	require.NoError(t, srv.Listen(cfg))
	require.NoError(t, srv.Close())
	require.Error(t, srv.Serve(cfg))
}
