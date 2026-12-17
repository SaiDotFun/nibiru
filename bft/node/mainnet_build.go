package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	dbm "github.com/cometbft/cometbft-db"

	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	cmtjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const SkipMainnetBuildCheckFlag = "unsafe-skip-mainnet-build-check"

const SkipMainnetBuildCheckWarning = "WARNING: mainnet build check bypassed by --unsafe-skip-mainnet-build-check. Signing remains enabled if configured."

// MainnetPlatformError reports unsupported mainnet platforms.
func MainnetPlatformError(goos, goarch string) error {
	if goos == "linux" && (goarch == "amd64" || goarch == "arm64") {
		return nil
	}
	return fmt.Errorf("platform %s/%s is unsupported (use linux/amd64 or linux/arm64)", goos, goarch)
}

// CheckChainBuild applies the build policy to a resolved chain ID.
func CheckChainBuild(chainID string, buildErr error) error {
	if chainID != types.NibiruMainnetChainID || buildErr == nil {
		return nil
	}
	return fmt.Errorf("cannot start on mainnet: %w (only non-validating nodes may use --%s)", buildErr, SkipMainnetBuildCheckFlag)
}

// CheckMainnetBuild checks the configured app chain, genesis file, and stored BFT identity.
// Only an incompatible build needs to look at the chain identity.
func CheckMainnetBuild(config *cfg.Config, appChainID string, buildErr error) error {
	if err := CheckChainBuild(appChainID, buildErr); err != nil || buildErr == nil {
		return err
	}
	genesis, genesisErr := types.GenesisDocFromFile(config.GenesisFile())
	if genesisErr == nil && genesis.ChainID == types.NibiruMainnetChainID {
		return CheckChainBuild(genesis.ChainID, buildErr)
	}

	db, err := openExistingBuildDB(config, "state")
	if err != nil {
		return fmt.Errorf("cannot check stored chain ID (%v): %w", buildErr, err)
	}
	if db != nil {
		defer db.Close()
		state, err := sm.NewStore(db, sm.StoreOptions{}).Load()
		if err != nil {
			return fmt.Errorf("read stored chain state: %w", err)
		}
		if err := CheckChainBuild(state.ChainID, buildErr); err != nil {
			return err
		}
		data, err := db.Get(genesisDocKey)
		if err != nil {
			return fmt.Errorf("read stored genesis: %w", err)
		}
		if len(data) > 0 {
			var saved types.GenesisDoc
			if err := cmtjson.Unmarshal(data, &saved); err != nil {
				return fmt.Errorf("decode stored genesis: %w", err)
			}
			if saved.ChainID != "" {
				return CheckChainBuild(saved.ChainID, buildErr)
			}
		}
		if state.ChainID != "" {
			return nil
		}
	}
	if genesisErr != nil && appChainID == "" {
		return fmt.Errorf("cannot determine whether the node is on mainnet (%v): %w", buildErr, genesisErr)
	}
	return nil
}

// ExistingBlockStoreChainID reads the SDK app's chain ID source on restart.
// An absent or empty block store has no chain ID.
func ExistingBlockStoreChainID(config *cfg.Config) (string, error) {
	db, err := openExistingBuildDB(config, "blockstore")
	if err != nil || db == nil {
		return "", err
	}
	blockStore := store.NewBlockStore(db)
	defer blockStore.Close()
	if meta := blockStore.LoadBaseMeta(); meta != nil {
		return meta.Header.ChainID, nil
	}
	return "", nil
}

func openExistingBuildDB(config *cfg.Config, name string) (dbm.DB, error) {
	backend := dbm.BackendType(config.DBBackend)
	if backend == dbm.MemDBBackend {
		return nil, nil
	}
	filename := name + ".db"
	if backend == dbm.BadgerDBBackend {
		filename = name
	}
	if _, err := os.Stat(filepath.Join(config.DBDir(), filename)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return cfg.DefaultDBProvider(&cfg.DBContext{ID: name, Config: config})
}
