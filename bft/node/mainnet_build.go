package node

import (
	"fmt"

	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const SkipMainnetBuildCheckFlag = "unsafe-skip-mainnet-build-check"

// MainnetPlatformError reports unsupported mainnet platforms.
func MainnetPlatformError(goos, goarch string) error {
	if goos == "linux" && (goarch == "amd64" || goarch == "arm64") {
		return nil
	}
	return fmt.Errorf("platform %s/%s is unsupported (use linux/amd64 or linux/arm64)", goos, goarch)
}

// CheckMainnetBuild reports an incompatible build before opening node state.
// Read genesis only when an incompatibility needs a chain ID decision.
func CheckMainnetBuild(genesisFile, configuredChainID string, buildErr error) error {
	if buildErr == nil {
		return nil
	}
	if configuredChainID != types.NibiruMainnetChainID {
		genesis, err := types.GenesisDocFromFile(genesisFile)
		if err != nil {
			return fmt.Errorf("cannot determine whether the node is on mainnet (%v): %w", buildErr, err)
		}
		if genesis.ChainID != types.NibiruMainnetChainID {
			return nil
		}
	}
	return fmt.Errorf("cannot start on mainnet: %w (only non-validating nodes may use --%s)", buildErr, SkipMainnetBuildCheckFlag)
}
