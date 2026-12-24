package node

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

type validatorInitApp struct {
	abci.BaseApplication
	update abci.ValidatorUpdate
}

func (a validatorInitApp) InitChain(context.Context, *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
	return &abci.ResponseInitChain{Validators: []abci.ValidatorUpdate{a.update}}, nil
}

func TestEmbeddedObserver(t *testing.T) {
	const mainnet = types.NibiruMainnetChainID
	unsupported := errors.New("unsupported build")
	for _, tc := range []struct {
		name           string
		chain          string
		buildErr       error
		active         bool
		remote         bool
		activateOnInit bool
		observer       bool
		stateSync      bool
		wantErr        string
	}{
		{name: "mainnet observer", chain: mainnet, buildErr: unsupported, observer: true},
		{name: "state sync observer", chain: mainnet, buildErr: unsupported, observer: true, stateSync: true},
		{name: "active validator", chain: mainnet, buildErr: unsupported, active: true, wantErr: "cannot start a mainnet validator"},
		{name: "remote signer", chain: mainnet, buildErr: unsupported, remote: true, wantErr: "remote signer"},
		{name: "activated in handshake", chain: mainnet, buildErr: unsupported, activateOnInit: true, wantErr: "validator after replay"},
		{name: "supported validator", chain: mainnet, active: true},
		{name: "localnet validator", chain: "localnet", active: true, buildErr: unsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := test.ResetTestRootWithChainID("observer", tc.chain)
			defer os.RemoveAll(config.RootDir)
			config.StateSync.Enable = tc.stateSync
			if tc.remote {
				config.PrivValidatorListenAddr = "tcp://127.0.0.1:0"
			}
			key, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
			require.NoError(t, err)
			var pv types.PrivValidator = types.NewMockPV()
			if tc.active {
				pv = privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
			}
			pk, err := pv.GetPubKey()
			require.NoError(t, err)
			var app abci.Application = abci.BaseApplication{}
			if tc.activateOnInit {
				app = validatorInitApp{update: abci.Ed25519ValidatorUpdate(pk.Bytes(), 10)}
			}
			n, err := NewNodeWithBuildCheck(tc.chain, tc.buildErr, config, pv, key, proxy.NewLocalClientCreator(app),
				DefaultGenesisDocProviderFunc(config), cfg.DefaultDBProvider, DefaultMetricsProvider(config.Instrumentation), log.NewNopLogger())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.ErrorIs(t, err, unsupported)
				return
			}
			require.NoError(t, err)
			defer n.OnStop()
			if tc.observer {
				require.Nil(t, n.PrivValidator())
			} else {
				require.Equal(t, pv, n.PrivValidator())
			}
			env, err := n.ConfigureRPC()
			require.NoError(t, err)
			require.Equal(t, pk, env.PubKey)
		})
	}
}

func TestRestartChainIdentity(t *testing.T) {
	config := test.ResetTestRootWithChainID("observer", "localnet")
	defer os.RemoveAll(config.RootDir)
	config.DBBackend = "goleveldb"
	db, err := cfg.DefaultDBProvider(&cfg.DBContext{ID: "state", Config: config})
	require.NoError(t, err)
	gen, err := types.GenesisDocFromFile(config.GenesisFile())
	require.NoError(t, err)
	gen.ChainID = types.NibiruMainnetChainID
	require.NoError(t, saveGenesisDoc(db, gen))
	require.NoError(t, db.Close())

	_, err = DefaultNewNode(config, log.NewNopLogger())
	require.ErrorContains(t, err, "chain ID mismatch")
	_, err = NewNodeWithBuildCheck("localnet", nil, config, types.NewMockPV(), nil, nil,
		DefaultGenesisDocProviderFunc(config), cfg.DefaultDBProvider, DefaultMetricsProvider(config.Instrumentation), log.NewNopLogger())
	require.ErrorContains(t, err, "chain ID mismatch")
}
