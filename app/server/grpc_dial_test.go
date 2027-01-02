package server

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The node's own gRPC client must reach the server grpc.address names, not
// whatever listens on 127.0.0.1 at the same port, while still reaching a
// wildcard [::] listener on Linux hosts where IPv6 is disabled.
func TestGRPCDialAddress(t *testing.T) {
	for listen, want := range map[string]string{
		"0.0.0.0:9090":           "127.0.0.1:9090",
		":9090":                  "127.0.0.1:9090",
		"[::]:9090":              "127.0.0.1:9090",
		"[0:0:0:0:0:0:0:0]:9090": "127.0.0.1:9090",
		"[::ffff:0.0.0.0]:9090":  "127.0.0.1:9090",
		"localhost:9090":         "localhost:9090",
		"127.0.0.1:39090":        "127.0.0.1:39090",
		"10.0.0.7:9090":          "10.0.0.7:9090",
		"[::1]:9090":             "[::1]:9090",
		"[fd00::7]:9090":         "[fd00::7]:9090",
		"grpc.node.x:9090":       "grpc.node.x:9090",
	} {
		got, err := grpcDialAddress(listen)
		require.NoError(t, err, listen)
		require.Equal(t, want, got, listen)
	}

	for _, invalid := range []string{"9090", "", ":::9090"} {
		_, err := grpcDialAddress(invalid)
		require.Error(t, err, invalid)
		require.ErrorContains(t, err, "invalid grpc address "+invalid)
	}
}

func TestGRPCDialAddressReachesListener(t *testing.T) {
	cases := []struct {
		name     string
		host     string
		wantHost string
		optional bool
	}{
		{name: "wildcard IPv4", host: "0.0.0.0", wantHost: "127.0.0.1"},
		{name: "wildcard empty", host: "", wantHost: "127.0.0.1"},
		{name: "wildcard IPv6", host: "::", wantHost: "127.0.0.1", optional: true},
		{name: "explicit IPv4", host: "127.0.0.1", wantHost: "127.0.0.1"},
		{name: "explicit IPv6 loopback", host: "::1", wantHost: "::1", optional: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", net.JoinHostPort(tc.host, "0"))
			if err != nil && tc.optional {
				t.Skipf("listener on %q unavailable: %v", tc.host, err)
			}
			require.NoError(t, err)
			defer ln.Close()

			_, port, err := net.SplitHostPort(ln.Addr().String())
			require.NoError(t, err)

			dialAddr, err := grpcDialAddress(net.JoinHostPort(tc.host, port))
			require.NoError(t, err)
			require.Equal(t, net.JoinHostPort(tc.wantHost, port), dialAddr)

			accepted := make(chan error, 1)
			go func() {
				c, err := ln.Accept()
				if err == nil {
					_ = c.Close()
				}
				accepted <- err
			}()

			conn, err := net.DialTimeout("tcp", dialAddr, time.Second)
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			require.NoError(t, <-accepted)
		})
	}
}
