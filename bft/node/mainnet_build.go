package node

import (
	"context"
	"fmt"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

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
	return fmt.Errorf("cannot start on mainnet: %w", buildErr)
}

// CheckMainnetBuild uses the genesis file as the chain identity and opens no databases.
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

// SplitChainIDPath identifies the standalone application before BFT starts signing.
const SplitChainIDPath = "/nibiru/startup/chain-id"

func checkSplitApp(ctx context.Context, app proxy.AppConns, chainID string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// A socket client can block in Flush after the request is queued.
	// Returning on timeout lets the caller stop the connection and unblock it.
	result := make(chan error, 1)
	go func() {
		result <- verifySplitChainID(ctx, app.Query(), chainID)
	}()
	select {
	case <-ctx.Done():
		return fmt.Errorf("query standalone ABCI chain ID: %w", ctx.Err())
	case err := <-result:
		return err
	}
}

func verifySplitChainID(ctx context.Context, query proxy.AppConnQuery, chainID string) error {
	res, err := query.Query(ctx, &abci.RequestQuery{Path: SplitChainIDPath})
	if err != nil {
		return fmt.Errorf("query standalone ABCI chain ID: %w", err)
	}
	if res == nil || res.Code != 0 || len(res.Value) == 0 {
		return fmt.Errorf("standalone ABCI did not report its chain ID, check that both binaries are upgraded")
	}
	if string(res.Value) != chainID {
		return fmt.Errorf("standalone ABCI chain ID %q disagrees with BFT %q", res.Value, chainID)
	}
	return nil
}
