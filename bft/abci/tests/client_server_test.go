package tests

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	abciclient "github.com/NibiruChain/nibiru/v2/bft/abci/client"
	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	abciserver "github.com/NibiruChain/nibiru/v2/bft/abci/server"
	cmtnet "github.com/NibiruChain/nibiru/v2/bft/libs/net"
)

func TestClientServerNoAddrPrefix(t *testing.T) {
	port, err := cmtnet.GetFreePort()
	require.NoError(t, err)
	addr := fmt.Sprintf("localhost:%d", port)
	transport := "socket"
	app := kvstore.NewInMemoryApplication()

	server, err := abciserver.NewServer(addr, transport, app)
	require.NoError(t, err, "expected no error on NewServer")
	err = server.Start()
	require.NoError(t, err, "expected no error on server.Start")
	t.Cleanup(func() {
		if err := server.Stop(); err != nil {
			t.Error(err)
		}
	})

	client, err := abciclient.NewClient(addr, transport, true)
	require.NoError(t, err, "expected no error on NewClient")
	err = client.Start()
	require.NoError(t, err, "expected no error on client.Start")
	t.Cleanup(func() {
		if err := client.Stop(); err != nil {
			t.Error(err)
		}
	})
}
