package server

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

func TestValidatorBuildGuard(t *testing.T) {
	goos, goarch := nodePlatform()
	for _, tc := range []struct {
		name, os, arch, chainID, compiler, wantErr string
		metadataErr                                error
		wantPlatformWarning                        bool
	}{
		{name: "native platform on localnet", os: goos, arch: goarch, chainID: "nibiru-localnet-0", compiler: expectedWasmCompiler, wantPlatformWarning: goos != "linux" || (goarch != "amd64" && goarch != "arm64")},
		{name: "mainnet amd64", os: "linux", arch: "amd64", chainID: appconst.SDK_CHAIN_ID_MAINNET, compiler: expectedWasmCompiler},
		{name: "mainnet arm64", os: "linux", arch: "arm64", chainID: appconst.SDK_CHAIN_ID_MAINNET, compiler: expectedWasmCompiler},
		{name: "mainnet macOS", os: "darwin", arch: "arm64", chainID: appconst.SDK_CHAIN_ID_MAINNET, compiler: expectedWasmCompiler, wantPlatformWarning: true, wantErr: "platform darwin/arm64"},
		{name: "mainnet other Linux arch", os: "linux", arch: "riscv64", chainID: appconst.SDK_CHAIN_ID_MAINNET, compiler: expectedWasmCompiler, wantPlatformWarning: true, wantErr: "platform linux/riscv64"},
		{name: "localnet macOS with alternate compiler", os: "darwin", arch: "arm64", chainID: "nibiru-localnet-0", compiler: "alternate", wantPlatformWarning: true},
		{name: "mainnet compiler mismatch", os: "linux", arch: "arm64", chainID: appconst.SDK_CHAIN_ID_MAINNET, compiler: "alternate", wantErr: "found \"alternate\""},
		{name: "mainnet legacy library", os: "linux", arch: "arm64", chainID: appconst.SDK_CHAIN_ID_MAINNET, metadataErr: errors.New("missing metadata"), wantErr: "missing metadata"},
		{name: "testnet legacy library", os: "linux", arch: "arm64", chainID: "nibiru-testnet-1", metadataErr: errors.New("missing metadata")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			vm := wasmvm.BuildInfo{Version: "1.5.10-nibiru.1", Compiler: tc.compiler, CompilerVersion: "7.4.2", Target: "aarch64-unknown-linux-gnu"}
			check := validatorBuildGuard(log.NewTMLogger(&logs), func() (string, string) { return tc.os, tc.arch }, vm, tc.metadataErr)
			if tc.wantErr == "" {
				require.NoError(t, check(tc.chainID))
			} else {
				require.ErrorContains(t, check(tc.chainID), tc.wantErr)
			}
			require.Contains(t, logs.String(), vm.Version)
			require.Contains(t, logs.String(), vm.CompilerVersion)
			require.Contains(t, logs.String(), vm.Target)
			require.Equal(t, tc.wantPlatformWarning, bytes.Contains(logs.Bytes(), []byte("platform is unsupported")))
		})
	}
}
