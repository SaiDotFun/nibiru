package server

import (
	"errors"
	"fmt"

	"github.com/NibiruChain/nibiru/v2/bft/node"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

const mainnetWasmCompiler = "singlepass"

func checkAppMainnetBuild(ctx *sdkserver.Context, embedded bool, buildErr error) error {
	if buildErr == nil {
		return nil
	}
	chainID := ctx.Viper.GetString(flags.FlagChainID)
	if err := node.CheckChainBuild(chainID, buildErr); err != nil || !embedded {
		return err
	}
	if chainID != "" {
		return node.CheckMainnetBuild(ctx.Config, chainID, buildErr)
	}

	// Match the SDK's chain ID lookup, which can use a different genesis file.
	appConfig := sdkserver.AppBlockStoreConfig(ctx.Viper)
	chainID, err := node.ExistingBlockStoreChainID(appConfig)
	if err != nil {
		return fmt.Errorf("read app chain ID from block store: %w", err)
	}
	if chainID == "" && appConfig.GenesisFile() != ctx.Config.GenesisFile() {
		genesis, err := cmttypes.GenesisDocFromFile(appConfig.GenesisFile())
		if err != nil {
			return fmt.Errorf("read app chain ID from genesis: %w", err)
		}
		chainID = genesis.ChainID
	}
	return node.CheckMainnetBuild(ctx.Config, chainID, buildErr)
}

func wasmCompilerError(expected string, vm wasmvm.BuildInfo, err error) error {
	compiler := vm.Compiler
	switch {
	case errors.Is(err, wasmvm.ErrMissingBuildMetadata):
		compiler = "singlepass"
	case err != nil:
		return fmt.Errorf("read libwasmvm compiler: %w", err)
	}
	if compiler != expected {
		return fmt.Errorf("requires libwasmvm compiler %q, found %q", expected, compiler)
	}
	return nil
}
