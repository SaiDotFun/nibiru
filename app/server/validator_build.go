package server

import (
	"context"
	"fmt"
	"runtime"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

func nodePlatform() (goos, goarch string) {
	return runtime.GOOS, runtime.GOARCH
}

func validatorBuildGuard(logger log.Logger, platform func() (string, string), vm wasmvm.BuildInfo, vmErr error) func(string) error {
	goos, goarch := platform()
	platformErr := node.ValidatorPlatformError(logger, goos, goarch)
	logger.Info("libwasmvm build", "version", vm.Version, "compiler", vm.Compiler,
		"compiler_version", vm.CompilerVersion, "target", vm.Target, "metadata_error", vmErr)

	return func(chainID string) error {
		if chainID != appconst.SDK_CHAIN_ID_MAINNET {
			return nil
		}
		if platformErr != nil {
			return platformErr
		}
		if vmErr != nil {
			return fmt.Errorf("mainnet validation requires libwasmvm build metadata: %w", vmErr)
		}
		if vm.Compiler != abci.MainnetWasmCompiler {
			return fmt.Errorf("mainnet validation requires libwasmvm compiler %q, found %q", abci.MainnetWasmCompiler, vm.Compiler)
		}
		return nil
	}
}

type standaloneValidatorApp struct {
	abci.Application
	mainnetValidatorErr error
}

func (app standaloneValidatorApp) Query(ctx context.Context, req *abci.RequestQuery) (*abci.ResponseQuery, error) {
	if req.Path != abci.ValidatorBuildQuery {
		return app.Application.Query(ctx, req)
	}
	if app.mainnetValidatorErr != nil {
		return &abci.ResponseQuery{Code: 1, Log: app.mainnetValidatorErr.Error()}, nil
	}
	return &abci.ResponseQuery{Value: []byte(abci.MainnetWasmCompiler)}, nil
}
