package node

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestCheckMainnetBuild(t *testing.T) {
	config := cfg.DefaultConfig().SetRoot(t.TempDir())
	config.Genesis = "genesis.json"
	for _, arch := range []string{"amd64", "arm64"} {
		require.NoError(t, CheckMainnetBuild(config, "", MainnetPlatformError("linux", arch)))
	}
	unsupported := MainnetPlatformError("darwin", "arm64")
	require.ErrorContains(t, MainnetPlatformError("linux", "riscv64"), "platform linux/riscv64")
	require.ErrorContains(t, CheckMainnetBuild(config, "", unsupported), "cannot determine whether the node is on mainnet")
	require.NoFileExists(t, filepath.Join(config.DBDir(), "state.db"))

	localnet := &types.GenesisDoc{ChainID: "nibiru-localnet-0"}
	require.NoError(t, localnet.SaveAs(config.GenesisFile()))
	require.NoError(t, CheckMainnetBuild(config, "", unsupported))
	require.ErrorContains(t, CheckMainnetBuild(config, types.NibiruMainnetChainID, unsupported), "cannot start on mainnet")

	mainnet := &types.GenesisDoc{ChainID: types.NibiruMainnetChainID}
	require.NoError(t, mainnet.SaveAs(config.GenesisFile()))
	for range 2 {
		require.ErrorContains(t, CheckMainnetBuild(config, "", unsupported), "platform darwin/arm64")
	}
	require.NoError(t, CheckMainnetBuild(config, "", MainnetPlatformError("linux", "amd64")))
}

func TestCheckMainnetBuildStoredChain(t *testing.T) {
	const localnet = "nibiru-localnet-0"
	for _, tc := range []struct {
		name, fileChain, storedGenesis, storedState string
		wantRefusal                                 bool
	}{
		{name: "mainnet with stale local genesis", fileChain: localnet, storedGenesis: types.NibiruMainnetChainID, wantRefusal: true},
		{name: "mainnet state with stale cached and file genesis", fileChain: localnet, storedGenesis: localnet, storedState: types.NibiruMainnetChainID, wantRefusal: true},
		{name: "archived local genesis", storedGenesis: localnet},
		{name: "local identity in both sources", fileChain: localnet, storedGenesis: localnet},
		{name: "mainnet file with local stored genesis", fileChain: types.NibiruMainnetChainID, storedGenesis: localnet, wantRefusal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := cfg.DefaultConfig().SetRoot(t.TempDir())
			config.DBBackend = "goleveldb"
			config.Genesis = "genesis.json"
			if tc.fileChain != "" {
				require.NoError(t, (&types.GenesisDoc{ChainID: tc.fileChain}).SaveAs(config.GenesisFile()))
			}
			dbc := &cfg.DBContext{ID: "state", Config: config}
			db, err := cfg.DefaultDBProvider(dbc)
			require.NoError(t, err)
			require.NoError(t, saveGenesisDoc(db, &types.GenesisDoc{ChainID: tc.storedGenesis}))
			stateStore := sm.NewStore(db, sm.StoreOptions{})
			if tc.storedState != "" {
				state, err := sm.MakeGenesisState(&types.GenesisDoc{
					ChainID: tc.storedState,
					Validators: []types.GenesisValidator{
						{PubKey: ed25519.GenPrivKey().PubKey(), Power: 1},
					},
				})
				require.NoError(t, err)
				require.NoError(t, stateStore.Save(state))
			}
			require.NoError(t, stateStore.SetOfflineStateSyncHeight(123))
			require.NoError(t, db.Close())

			err = CheckMainnetBuild(config, "", MainnetPlatformError("darwin", "arm64"))
			if tc.wantRefusal {
				require.ErrorContains(t, err, "cannot start on mainnet")
			} else {
				require.NoError(t, err)
			}
			db, err = cfg.DefaultDBProvider(dbc)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			height, err := sm.NewStore(db, sm.StoreOptions{}).GetOfflineStateSyncHeight()
			require.NoError(t, err)
			require.EqualValues(t, 123, height)
		})
	}
}
