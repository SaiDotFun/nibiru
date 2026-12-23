package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The node's own gRPC client must reach the server grpc.address names, not
// whatever listens on 127.0.0.1 at the same port.
func TestGrpcDialAddress(t *testing.T) {
	for listen, want := range map[string]string{
		"0.0.0.0:9090":     "127.0.0.1:9090",
		":9090":            "127.0.0.1:9090",
		"[::]:9090":        "[::1]:9090",
		"localhost:9090":   "localhost:9090",
		"127.0.0.1:39090":  "127.0.0.1:39090",
		"10.0.0.7:9090":    "10.0.0.7:9090",
		"[fd00::7]:9090":   "[fd00::7]:9090",
		"grpc.node.x:9090": "grpc.node.x:9090",
	} {
		got, err := grpcDialAddress(listen)
		require.NoError(t, err, listen)
		require.Equal(t, want, got, listen)
	}

	_, err := grpcDialAddress("9090")
	require.Error(t, err)
}
