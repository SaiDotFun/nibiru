package net

import (
	"fmt"
	"math/rand/v2"
	"net"
	"strings"
	"sync/atomic"
)

// Ports for GetFreePort. They are below the ranges that Linux and macOS use for
// outgoing connections, so a connection cannot take one before the caller listens.
const (
	minFreePort = 12000
	numFreePort = 14000
)

// lastFreePort makes the ports of one process distinct. Processes start at
// different places.
var lastFreePort atomic.Uint32

func init() { lastFreePort.Store(rand.Uint32N(numFreePort)) }

// Connect dials the given address and returns a net.Conn. The protoAddr argument should be prefixed with the protocol,
// eg. "tcp://127.0.0.1:8080" or "unix:///tmp/test.sock"
func Connect(protoAddr string) (net.Conn, error) {
	proto, address := ProtocolAndAddress(protoAddr)
	conn, err := net.Dial(proto, address)
	return conn, err
}

// ProtocolAndAddress splits an address into the protocol and address components.
// For instance, "tcp://127.0.0.1:8080" will be split into "tcp" and "127.0.0.1:8080".
// If the address has no protocol prefix, the default is "tcp".
func ProtocolAndAddress(listenAddr string) (string, string) {
	protocol, address := "tcp", listenAddr
	parts := strings.SplitN(address, "://", 2)
	if len(parts) == 2 {
		protocol, address = parts[0], parts[1]
	}
	return protocol, address
}

// GetFreePort returns a localhost port that nothing is listening on.
func GetFreePort() (int, error) {
	var err error
	for range numFreePort {
		port := minFreePort + int(lastFreePort.Add(1)%numFreePort)
		var l net.Listener
		if l, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			return port, l.Close()
		}
	}
	return 0, fmt.Errorf("no free port from %d to %d: %w", minFreePort, minFreePort+numFreePort-1, err)
}
