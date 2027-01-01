package keeper

import (
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	snapshot "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func TestSnapshotCodeCoverage(t *testing.T) {
	code, err := os.ReadFile("../testdata/reflect.wasm")
	require.NoError(t, err)
	hash, err := wasmvm.CreateChecksum(code)
	require.NoError(t, err)
	compressed, err := ioutils.GzipIt(code)
	require.NoError(t, err)
	other, err := os.ReadFile("../testdata/burner.wasm")
	require.NoError(t, err)
	unrelated, err := ioutils.GzipIt(other)
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		ids     int
		stream  [][]byte
		wantErr string
	}{
		{"no codes", 0, nil, ""},
		{"missing unpinned code", 1, nil, "missing"},
		{"two IDs share one binary", 2, [][]byte{compressed}, ""},
		{"same binary repeated", 1, [][]byte{compressed, compressed}, ""},
		{"wrong code", 1, [][]byte{unrelated}, "unexpected"},
		{"additional code", 1, [][]byte{compressed, unrelated}, "unexpected"},
		{"invalid gzip", 1, [][]byte{{1, 2}}, "gzip"},
		{"truncated gzip", 1, [][]byte{compressed[:len(compressed)-5]}, "EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, ctx := setupKeeper(t)
			for id := 1; id <= tc.ids; id++ {
				k.storeCodeInfo(ctx, uint64(id), types.CodeInfo{CodeHash: hash})
			}
			s := NewWasmSnapshotter(ctx.MultiStore(), k)
			n := 0
			err := s.RestoreExtension(1, SnapshotFormat, func() ([]byte, error) {
				if n == len(tc.stream) {
					return nil, io.EOF
				}
				n++
				return tc.stream[n-1], nil
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.ErrorIs(t, err, snapshot.ErrInvalidSnapshot)
				return
			}
			require.NoError(t, err)
			for id := 1; id <= tc.ids; id++ {
				got, err := k.GetByteCode(ctx, uint64(id))
				require.NoError(t, err)
				require.Equal(t, code, got)
			}
		})
	}
}
