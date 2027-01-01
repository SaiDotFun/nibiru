package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

func TestStartupChainID(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Viper.Set(flags.FlagChainID, cmttypes.NibiruMainnetChainID)
	id, err := startupChainID(ctx, false)
	require.NoError(t, err)
	require.Equal(t, cmttypes.NibiruMainnetChainID, id)
	_, err = startupChainID(ctx, true)
	require.ErrorContains(t, err, "read chain ID")
	path := ctx.Config.GenesisFile()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	_, err = startupChainID(ctx, false)
	require.ErrorContains(t, err, "read chain ID")
	genesis := cmttypes.GenesisDoc{ChainID: cmttypes.NibiruMainnetChainID}
	require.NoError(t, genesis.SaveAs(path))
	for _, embedded := range []bool{false, true} {
		ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
		_, err = startupChainID(ctx, embedded)
		require.ErrorContains(t, err, "disagrees with genesis")
		ctx.Viper.Set(flags.FlagChainID, "")
		id, err = startupChainID(ctx, embedded)
		require.NoError(t, err)
		require.Equal(t, genesis.ChainID, id)
	}
}

func TestStandaloneStartupQuery(t *testing.T) {
	app := standaloneApp{abci.BaseApplication{}, cmttypes.NibiruMainnetChainID}
	res, err := app.Query(context.Background(), &abci.RequestQuery{Path: node.SplitChainIDPath})
	require.NoError(t, err)
	require.Equal(t, cmttypes.NibiruMainnetChainID, string(res.Value))
	res, err = app.Query(context.Background(), &abci.RequestQuery{Path: "/app/version"})
	require.NoError(t, err)
	require.Empty(t, res.Value)
}

func TestWasmCompilerError(t *testing.T) {
	for _, tc := range []struct {
		name, expected, compiler, wantErr string
		metadataErr                       error
	}{
		{name: "cranelift", expected: mainnetWasmCompiler, compiler: "cranelift"},
		{name: "singlepass", expected: mainnetWasmCompiler, compiler: "singlepass", wantErr: "found \"singlepass\""},
		{name: "legacy singlepass", expected: mainnetWasmCompiler, metadataErr: wasmvm.ErrMissingBuildMetadata, wantErr: "found \"singlepass\""},
		{name: "malformed metadata", expected: mainnetWasmCompiler, metadataErr: errors.New("invalid libwasmvm build metadata"), wantErr: "invalid libwasmvm build metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := wasmCompilerError(tc.expected, wasmvm.BuildInfo{Compiler: tc.compiler}, tc.metadataErr)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}
