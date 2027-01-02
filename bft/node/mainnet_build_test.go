package node

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestCheckMainnetBuild(t *testing.T) {
	genesisFile := filepath.Join(t.TempDir(), "genesis.json")
	for _, arch := range []string{"amd64", "arm64"} {
		require.NoError(t, CheckMainnetBuild(genesisFile, MainnetPlatformError("linux", arch)))
	}
	unsupported := MainnetPlatformError("darwin", "arm64")
	require.ErrorContains(t, MainnetPlatformError("linux", "riscv64"), "platform linux/riscv64")
	require.ErrorContains(t, CheckMainnetBuild(genesisFile, unsupported), "cannot determine whether the node is on mainnet")

	localnet := &types.GenesisDoc{ChainID: "nibiru-localnet-0"}
	require.NoError(t, localnet.SaveAs(genesisFile))
	require.NoError(t, CheckMainnetBuild(genesisFile, unsupported))

	mainnet := &types.GenesisDoc{ChainID: types.NibiruMainnetChainID}
	require.NoError(t, mainnet.SaveAs(genesisFile))
	for range 2 {
		require.ErrorContains(t, CheckMainnetBuild(genesisFile, unsupported), "platform darwin/arm64")
	}
	require.NoError(t, CheckMainnetBuild(genesisFile, MainnetPlatformError("linux", "amd64")))
}

type startupConns struct {
	proxy.AppConns
	query proxy.AppConnQuery
}

func (s startupConns) Query() proxy.AppConnQuery { return s.query }

type startupQuery struct {
	proxy.AppConnQuery
	response *abci.ResponseQuery
	err      error
}

func (q startupQuery) Query(_ context.Context, req *abci.RequestQuery) (*abci.ResponseQuery, error) {
	if req.Path != SplitChainIDPath {
		return nil, errors.New("unexpected startup query")
	}
	return q.response, q.err
}

func TestCheckSplitApp(t *testing.T) {
	mainnet := []byte(types.NibiruMainnetChainID)
	for _, tc := range []struct {
		name     string
		response *abci.ResponseQuery
		err      error
		want     string
	}{
		{"supported", &abci.ResponseQuery{Value: mainnet}, nil, ""},
		{"mismatch", &abci.ResponseQuery{Value: []byte("localnet")}, nil, "disagrees"},
		{"old application", &abci.ResponseQuery{Code: 1, Value: mainnet}, nil, "did not report"},
		{"empty", &abci.ResponseQuery{}, nil, "did not report"},
		{"missing", nil, nil, "did not report"},
		{"transport", nil, errors.New("disconnected"), "disconnected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSplitApp(context.Background(), startupConns{query: startupQuery{response: tc.response, err: tc.err}}, types.NibiruMainnetChainID)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

type stalledStartupQuery struct {
	proxy.AppConnQuery
	release chan struct{}
}

func (q stalledStartupQuery) Query(context.Context, *abci.RequestQuery) (*abci.ResponseQuery, error) {
	<-q.release
	return nil, errors.New("connection closed")
}

func TestSplitAppDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	q := stalledStartupQuery{release: make(chan struct{})}
	defer close(q.release)
	done := make(chan error, 1)
	go func() { done <- checkSplitApp(ctx, startupConns{query: q}, types.NibiruMainnetChainID) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(2 * time.Second):
		t.Fatal("blocked waiting for a stalled ABCI connection")
	}
}
