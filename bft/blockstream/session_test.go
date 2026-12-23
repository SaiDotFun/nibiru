package blockstream

import (
	"bytes"
	"flag"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	search "github.com/NibiruChain/nibiru/v2/search/record"
)

var update = flag.Bool("update", false, "rewrite testdata/session.bin")

// TestSession holds the server to the bytes that the Rust client is tested
// with, in search/crates/feed/src/stream_test.rs.
func TestSession(t *testing.T) {
	c := newChain(t, 3)
	s, err := start(c.path, c.states, c.blocks, search.EncodeBlock, log.NewNopLogger(), never, helloTimeout)
	require.NoError(t, err)
	defer s.Stop()
	reader := c.dial()
	var sent bytes.Buffer
	reader.in.Reset(io.TeeReader(reader.Conn, &sent))
	reader.latest(3)
	reader.hello("test-1", 1, c.hash(1))
	for range 2 {
		kind, _ := reader.next()
		require.Equal(t, "B", string(kind))
	}
	c.grow(1)
	s.Wake()
	reader.latest(4)
	kind, _ := reader.next()
	require.Equal(t, "B", string(kind))

	const path = "testdata/session.bin"
	if *update {
		require.NoError(t, os.MkdirAll("testdata", 0o755))
		require.NoError(t, os.WriteFile(path, sent.Bytes(), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, sent.Bytes())
}
