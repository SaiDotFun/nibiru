package server

import (
	"context"
	"errors"
	"fmt"
	"os"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

const mainnetWasmCompiler = "cranelift"

// The standalone app may share its home with a BFT process that holds
// the block store lock. Never open that store to resolve the chain ID.
func startupChainID(ctx *sdkserver.Context, embedded bool) (string, error) {
	configured := ctx.Viper.GetString(flags.FlagChainID)
	genesis, err := cmttypes.GenesisDocFromFile(ctx.Config.GenesisFile())
	if err != nil {
		if !embedded && configured != "" && errors.Is(err, os.ErrNotExist) {
			return configured, nil
		}
		return "", fmt.Errorf("read chain ID from genesis: %w", err)
	}
	if configured != "" && configured != genesis.ChainID {
		return "", fmt.Errorf("configured chain ID %q disagrees with genesis %q", configured, genesis.ChainID)
	}
	return genesis.ChainID, nil
}

// Only the standalone server needs to identify itself to a separate BFT
// process. This check also works before InitChain and during state sync.
type standaloneApp struct {
	abci.Application
	chainID string
}

func (app standaloneApp) Query(ctx context.Context, req *abci.RequestQuery) (*abci.ResponseQuery, error) {
	if req.Path == node.SplitChainIDPath {
		return &abci.ResponseQuery{Value: []byte(app.chainID)}, nil
	}
	return app.Application.Query(ctx, req)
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
