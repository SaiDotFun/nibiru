package rpc_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/inspect/rpc"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtnet "github.com/NibiruChain/nibiru/v2/bft/libs/net"
)

// The address must be free as soon as the server returns.
func TestListenAndServeFreesAddress(t *testing.T) {
	port, err := cmtnet.GetFreePort()
	require.NoError(t, err)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	srv := rpc.Server{
		Addr:    "tcp://" + addr,
		Handler: http.NotFoundHandler(),
		Logger:  log.NewNopLogger(),
		Config:  config.TestRPCConfig(),
	}
	// The race is narrow, so one round rarely shows it.
	for i := 0; i < 1000; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		served := make(chan error, 1)
		go func() { served <- srv.ListenAndServe(ctx) }()
		cancel()
		require.ErrorIs(t, <-served, net.ErrClosed)

		listener, err := net.Listen("tcp", addr)
		require.NoError(t, err, "round %d", i)
		require.NoError(t, listener.Close())
	}
}
