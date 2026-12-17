package server

import (
	"fmt"
	"runtime"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

// Change this with the release build when the compiler switch is activated.
const expectedWasmCompiler = "singlepass"

func nodePlatform() (goos, goarch string) {
	return runtime.GOOS, runtime.GOARCH
}

func validatorBuildGuard(logger log.Logger, platform func() (string, string), vm wasmvm.BuildInfo, vmErr error) func(string) error {
	goos, goarch := platform()
	supported := goos == "linux" && (goarch == "amd64" || goarch == "arm64")
	if !supported {
		logger.Error("WARNING: platform is unsupported for mainnet validation", "os", goos, "arch", goarch)
	}
	logger.Info("libwasmvm build", "version", vm.Version, "compiler", vm.Compiler,
		"compiler_version", vm.CompilerVersion, "target", vm.Target, "metadata_error", vmErr)

	return func(chainID string) error {
		if chainID != appconst.SDK_CHAIN_ID_MAINNET {
			return nil
		}
		if !supported {
			return fmt.Errorf("platform %s/%s is unsupported for mainnet validation (use linux/amd64 or linux/arm64)", goos, goarch)
		}
		if vmErr != nil {
			return fmt.Errorf("mainnet validation requires libwasmvm build metadata: %w", vmErr)
		}
		if vm.Compiler != expectedWasmCompiler {
			return fmt.Errorf("mainnet validation requires libwasmvm compiler %q, found %q", expectedWasmCompiler, vm.Compiler)
		}
		return nil
	}
}
