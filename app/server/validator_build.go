package server

import (
	"errors"
	"fmt"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

const mainnetWasmCompiler = "singlepass"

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
