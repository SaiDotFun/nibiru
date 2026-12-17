package node

import (
	"fmt"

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

// CheckMainnetBuild uses the genesis file as the chain identity and opens no databases.
// A mainnet home carrying a non-mainnet genesis file bypasses this build check.
func CheckMainnetBuild(genesisFile string, buildErr error) error {
	if buildErr == nil {
		return nil
	}
	genesis, err := types.GenesisDocFromFile(genesisFile)
	if err != nil {
		return fmt.Errorf("cannot determine whether the node is on mainnet (%v): %w", buildErr, err)
	}
	return CheckChainBuild(genesis.ChainID, buildErr)
}
