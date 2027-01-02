package http_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	"github.com/NibiruChain/nibiru/v2/bft/light/provider"
	lighthttp "github.com/NibiruChain/nibiru/v2/bft/light/provider/http"
	rpchttp "github.com/NibiruChain/nibiru/v2/bft/rpc/client/http"
	jsonrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	rpctest "github.com/NibiruChain/nibiru/v2/bft/rpc/test"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestNewProvider(t *testing.T) {
	c, err := lighthttp.New("chain-test", "192.168.0.1:26657")
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%s", c), "http{http://192.168.0.1:26657}")

	c, err = lighthttp.New("chain-test", "http://153.200.0.1:26657")
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%s", c), "http{http://153.200.0.1:26657}")

	c, err = lighthttp.New("chain-test", "153.200.0.1")
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%s", c), "http{http://153.200.0.1}")
}

func TestProvider(t *testing.T) {
	app := kvstore.NewInMemoryApplication()
	app.RetainBlocks = 10
	node := rpctest.StartTendermint(app)

	cfg := rpctest.GetConfig()
	defer os.RemoveAll(cfg.RootDir)
	rpcAddr := cfg.RPC.ListenAddress
	genDoc, err := types.GenesisDocFromFile(cfg.GenesisFile())
	require.NoError(t, err)
	chainID := genDoc.ChainID

	httpClient, err := jsonrpcclient.DefaultHTTPClient(rpcAddr)
	require.NoError(t, err)
	c, err := rpchttp.NewWithClient(rpcAddr, "/websocket", httpClient)
	require.Nil(t, err)

	p := lighthttp.NewWithClient(chainID, c)
	require.NoError(t, err)
	require.NotNil(t, p)

	// let it produce some blocks, until it has pruned the first one
	require.Eventually(t, func() bool {
		status, err := c.Status(context.Background())
		return err == nil && status.SyncInfo.LatestBlockHeight >= 10 &&
			status.SyncInfo.EarliestBlockHeight > 1
	}, 30*time.Second, 20*time.Millisecond)

	// let's get the highest block
	lb, err := p.LightBlock(context.Background(), 0)
	require.NoError(t, err)
	require.NotNil(t, lb)
	assert.Greater(t, lb.Height, int64(0))

	// let's check this is valid somehow
	assert.Nil(t, lb.ValidateBasic(chainID))

	// historical queries now work :)
	lower := lb.Height - 3
	lb, err = p.LightBlock(context.Background(), lower)
	require.NoError(t, err)
	assert.Equal(t, lower, lb.Height)

	// fetching missing heights (both future and pruned) should return appropriate errors
	lb, err = p.LightBlock(context.Background(), lb.Height+1000)
	require.Error(t, err)
	require.Nil(t, lb)
	assert.Equal(t, provider.ErrHeightTooHigh, err)

	lb, err = p.LightBlock(context.Background(), 1)
	require.Error(t, err)
	require.Nil(t, lb)
	assert.Equal(t, provider.ErrLightBlockNotFound, err)

	// stop the full node and check that a no response error is returned
	rpctest.StopTendermint(node)
	// The stopped node still answers on open connections, so make a new one.
	httpClient.CloseIdleConnections()
	lb, err = p.LightBlock(context.Background(), lower+2)
	// we should see a connection refused
	require.Error(t, err)
	require.Contains(t, err.Error(), "connection refused")
	require.Nil(t, lb)
}
