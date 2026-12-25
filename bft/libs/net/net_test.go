package net

import (
	"fmt"
	"io"
	"os"
	"os/exec"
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
	next := ownPorts.first + ownPorts.last%(blockSize-1) + 1
	l, err := listenLocal(next)
	require.NoError(t, err)
	defer l.Close()
	port, err := GetFreePort()
	require.NoError(t, err)
	require.NotEqual(t, next, port)
}

// Test binaries run at the same time, so none may get another one's ports.
func TestGetFreePortDiffersBetweenProcesses(t *testing.T) {
	const child = "GET_FREE_PORT_CHILD"
	if os.Getenv(child) != "" {
		port, err := GetFreePort()
		require.NoError(t, err)
		fmt.Printf("port=%d\n", port)
		_, _ = io.Copy(io.Discard, os.Stdin) // run until the parent has all ports
		return
	}

	var stdins []io.Closer
	var outputs []io.Reader
	var children []*exec.Cmd
	defer func() {
		// Stop all of them before waiting. With -race each takes 1s to exit.
		for _, stdin := range stdins {
			_ = stdin.Close()
		}
		for _, cmd := range children {
			_ = cmd.Wait()
		}
	}()
	for range 20 {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		stdin, err := cmd.StdinPipe()
		require.NoError(t, err)
		stdout, err := cmd.StdoutPipe()
		require.NoError(t, err)
		require.NoError(t, cmd.Start())
		stdins, outputs, children = append(stdins, stdin), append(outputs, stdout), append(children, cmd)
	}

	// All of them are running, so they claim their blocks at about the same time.
	blocks := make(map[int]bool)
	for _, stdout := range outputs {
		var port int
		_, err := fmt.Fscanf(stdout, "port=%d\n", &port)
		require.NoError(t, err)
		block := (port - firstPort) / blockSize
		require.False(t, blocks[block], "two processes share port block %d", block)
		blocks[block] = true
	}
}
