package net

import (
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProtocolAndAddress(t *testing.T) {

	cases := []struct {
		fullAddr string
		proto    string
		addr     string
	}{
		{
			"tcp://mydomain:80",
			"tcp",
			"mydomain:80",
		},
		{
			"mydomain:80",
			"tcp",
			"mydomain:80",
		},
		{
			"unix://mydomain:80",
			"unix",
			"mydomain:80",
		},
	}

	for _, c := range cases {
		proto, addr := ProtocolAndAddress(c.fullAddr)
		assert.Equal(t, proto, c.proto)
		assert.Equal(t, addr, c.addr)
	}
}

func TestGetFreePort(t *testing.T) {
	seen := make(map[int]bool)
	for range 100 {
		port, err := GetFreePort()
		require.NoError(t, err)
		require.False(t, seen[port], "port %d returned twice", port)
		seen[port] = true
		// Linux gives out ports from 32768 for outgoing connections.
		require.Less(t, port, 32768)
	}

	// A port in use is skipped.
	next := minFreePort + int((lastFreePort.Load()+1)%numFreePort)
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", next))
	require.NoError(t, err)
	defer l.Close()
	port, err := GetFreePort()
	require.NoError(t, err)
	require.NotEqual(t, next, port)
}
