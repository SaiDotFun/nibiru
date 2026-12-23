package node

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

func TestNodeStreamsBlocks(t *testing.T) {
	config := test.ResetTestRoot("block_stream")
	defer os.RemoveAll(config.RootDir)
	config.RPC.GRPCListenAddress = ""
	// The default test timeouts are shorter than one sync of a busy disk.
	config.Consensus.TimeoutPropose = 3 * time.Second
	config.Consensus.TimeoutPrevote = time.Second
	config.Consensus.TimeoutPrecommit = time.Second
	config.Storage.BlockStreamSocket = filepath.Join(config.RootDir, "blocks.sock")
	n, err := DefaultNewNode(config, log.TestingLogger())
	require.NoError(t, err)
	require.NoError(t, n.Start())

	conn, err := net.Dial("unix", config.Storage.BlockStreamSocket)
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
	require.NoError(t, n.Stop())
	_, err = io.Copy(io.Discard, in)
	require.NoError(t, err)
	_, err = os.Stat(config.Storage.BlockStreamSocket)
	require.ErrorIs(t, err, os.ErrNotExist)
}
