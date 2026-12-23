package keeper

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"

	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func TestSnapshotRestoreNeedsEveryBytecode(t *testing.T) {
	f := newXFixture(t)
	k := f.keepers.WasmKeeper
	require.NoError(t, finalizeV1(f.ctx, k))

	// The VM reports an error for a checksum it does not hold.
	f.engine.GetCodeFn = func(hash wasmvm.Checksum) (wasmvm.WasmCode, error) {
		if code, ok := f.codes[string(hash)]; ok {
			return code, nil
		}
		return nil, errors.New("no such file")
	}
	for hash := range f.codes {
		delete(f.codes, hash)
	}
	require.ErrorIs(t, finalizeV1(f.ctx, k), types.ErrNotFound)
}
