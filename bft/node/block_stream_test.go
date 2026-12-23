package node

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
)

// startBlockStreamNode returns a running node and the heights it reports to its
// commit observer.
func startBlockStreamNode(t *testing.T, socket string, logger log.Logger) (*Node, <-chan int64) {
	config := test.ResetTestRoot("block_stream")
	t.Cleanup(func() { os.RemoveAll(config.RootDir) })
	config.RPC.GRPCListenAddress = ""
	// The default test timeouts are shorter than one sync of a busy disk.
	config.Consensus.TimeoutPropose = 3 * time.Second
	config.Consensus.TimeoutPrevote = time.Second
	config.Consensus.TimeoutPrecommit = time.Second
	config.Storage.BlockStreamSocket = socket
	n, err := DefaultNewNode(config, logger)
	require.NoError(t, err)
	heights := make(chan int64, 1000)
	WithCommitObserver(func(block sm.CommittedBlock) {
		select {
		case heights <- block.Height:
		default:
		}
	})(n)
	require.NoError(t, n.Start())
	return n, heights
}

func requireCommits(t *testing.T, heights <-chan int64) {
	t.Helper()
	for want := int64(1); want <= 2; want++ {
		select {
		case height := <-heights:
			require.Equal(t, want, height)
		case <-time.After(20 * time.Second):
			t.Fatalf("height %d was not reported", want)
		}
	}
}

func TestNodeStreamsBlocks(t *testing.T) {
	// A relative path starts at the node's home, not the working directory.
	n, heights := startBlockStreamNode(t, "blocks.sock", log.TestingLogger())
	path := filepath.Join(n.config.RootDir, "blocks.sock")
	conn, err := net.Dial("unix", path)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
	_, err = fmt.Fprintf(conn, "%s 0 -\n", n.GenesisDoc().ChainID)
	require.NoError(t, err)
	in := bufio.NewReader(conn)
	for blocks := 0; blocks < 3; {
		var head [5]byte
		_, err := io.ReadFull(in, head[:])
		require.NoError(t, err)
		_, err = in.Discard(int(binary.BigEndian.Uint32(head[1:])))
		require.NoError(t, err)
		require.Contains(t, "LB", string(head[0]))
		if head[0] == 'B' {
			blocks++
		}
	}
	// The stream does not replace the observer that was already set.
	requireCommits(t, heights)
	require.NoError(t, n.Stop())
	_, err = io.Copy(io.Discard, in)
	require.NoError(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// syncBuffer can be read while the node still logs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNodeRunsWithoutItsBlockStream(t *testing.T) {
	var logs syncBuffer
	n, heights := startBlockStreamNode(t, "missing/blocks.sock", log.NewTMLogger(&logs))
	requireCommits(t, heights)
	require.Nil(t, n.blockStream)
	require.NoError(t, n.Stop())
	require.Contains(t, logs.String(), "Block stream unavailable")
}
