package net

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
)

// Ports for GetFreePort, in blocks. They are below the ranges that Linux and
// macOS use for outgoing connections, so a connection cannot take one before
// the caller listens.
const (
	firstPort  = 10000
	portBlocks = 80
	blockSize  = 200
)

// ownPorts is the block that this process hands ports out from.
var ownPorts struct {
	sync.Mutex
	// claim listens on the block's first port until the process exits, so
	// test binaries that run at the same time use different blocks.
	claim net.Listener
	first int
	last  int // offset of the latest port in the block
}

func listenLocal(port int) (net.Listener, error) {
	return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
}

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

// GetFreePort returns a localhost port that nothing is listening on. No other
// process gets the same port from GetFreePort while this one runs.
func GetFreePort() (int, error) {
	own := &ownPorts
	own.Lock()
	defer own.Unlock()

	start := rand.IntN(portBlocks)
	for i := 0; own.claim == nil; i++ {
		if i == portBlocks {
			return 0, errors.New("other processes use all port blocks")
		}
		own.first = firstPort + (start+i)%portBlocks*blockSize
		if l, err := listenLocal(own.first); err == nil {
			own.claim = l
		}
	}

	for range blockSize - 1 {
		own.last = own.last%(blockSize-1) + 1
		if l, err := listenLocal(own.first + own.last); err == nil {
			return own.first + own.last, l.Close()
		}
	}
	return 0, fmt.Errorf("all ports from %d to %d are in use", own.first+1, own.first+blockSize-1)
}
