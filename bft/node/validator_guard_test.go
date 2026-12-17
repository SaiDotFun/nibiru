package node

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
)

func TestNodeValidatorGuard(t *testing.T) {
	for _, tc := range []struct {
		name      string
		validator bool
		reject    bool
		remote    bool
	}{
		{name: "reject active validator", validator: true, reject: true},
		{name: "reject remote validator and release listener", validator: true, reject: true, remote: true},
		{name: "start full node with unused key", reject: true},
		{name: "start compatible validator", validator: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := test.ResetTestRoot("validator_guard")
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(config.RootDir)) })
			config.P2P.ListenAddress = "tcp://127.0.0.1:0"
			config.P2P.PexReactor = false
			config.RPC.ListenAddress = ""
			config.RPC.GRPCListenAddress = ""
			signer := privval.LoadFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
			var socket string
			if tc.remote {
				socket = filepath.Join(config.RootDir, "signer.sock")
				config.PrivValidatorListenAddr = "unix://" + socket
				endpoint := privval.NewSignerDialerEndpoint(log.NewNopLogger(), privval.DialUnixFn(socket))
				remote := privval.NewSignerServer(endpoint, test.DefaultTestChainID, signer)
				go func() { _ = remote.Start() }()
				t.Cleanup(func() { require.NoError(t, remote.Stop()) })
			}
			if !tc.validator {
				signer = privval.GenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
				signer.Save()
			}
			nodeKey, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
			require.NoError(t, err)

			reason := errors.New("incompatible validator build")
			n, err := NewNode(config, signer, nodeKey, proxy.NewLocalClientCreator(kvstore.NewInMemoryApplication()),
				DefaultGenesisDocProviderFunc(config), cfg.DefaultDBProvider, DefaultMetricsProvider(config.Instrumentation),
				log.NewNopLogger(), WithValidatorGuard(func(chainID string) error {
					require.Equal(t, test.DefaultTestChainID, chainID)
					if tc.reject {
						return reason
					}
					return nil
				}))
			require.NoError(t, err)
			if tc.validator && tc.reject {
				require.ErrorIs(t, n.Start(), reason)
				require.False(t, n.IsRunning())
				require.False(t, n.IsListening())
				if tc.remote {
					listener, err := net.Listen("unix", socket)
					require.NoError(t, err, "the rejected node still owns the remote signer socket")
					require.NoError(t, listener.Close())
				}
				return
			}
			require.NoError(t, n.Start())
			t.Cleanup(func() { require.NoError(t, n.proxyApp.Stop()) })
			t.Cleanup(func() { require.NoError(t, n.Stop()) })
		})
	}
}

func TestDisabledSigner(t *testing.T) {
	pv := privval.GenFilePV("", "")
	reason := errors.New("incompatible validator build")
	signer := disabledSigner{pv, reason}
	pubKey, err := signer.GetPubKey()
	require.NoError(t, err)
	require.Equal(t, pv.Key.PubKey, pubKey)
	require.ErrorIs(t, signer.SignVote(test.DefaultTestChainID, &cmtproto.Vote{}), reason)
	require.ErrorIs(t, signer.SignProposal(test.DefaultTestChainID, &cmtproto.Proposal{}), reason)
}
