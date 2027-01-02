package localnet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func TestWaitForTxResult(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	attempts := 0
	delivered := &sdk.TxResponse{Code: 7}
	result, err := waitForTxResult(ctx, "hash", func() (*sdk.TxResponse, error) {
		attempts++
		switch attempts {
		case 1:
			return nil, errors.New("tx not found")
		case 2:
			return nil, nil
		default:
			return delivered, nil
		}
	})
	require.NoError(t, err)
	require.Same(t, delivered, result)
	require.Equal(t, 3, attempts)
}

func TestWaitForTxResultCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	missing := errors.New("index unavailable")
	_, err := waitForTxResult(ctx, "abc123", func() (*sdk.TxResponse, error) {
		cancel()
		return nil, missing
	})
	require.ErrorIs(t, err, missing)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "abc123")
}

func TestValidatorLockSharedByNodeHome(t *testing.T) {
	var cli CLI
	cli.ClientCtx = cli.ClientCtx.WithHomeDir(t.TempDir())
	first, err := cli.LockValidator()
	require.NoError(t, err)
	defer func() { require.NoError(t, first.Unlock()) }()

	other := flock.New(first.Path())
	locked, err := other.TryLock()
	require.NoError(t, err)
	require.False(t, locked)

	require.NoError(t, first.Unlock())
	locked, err = other.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	require.NoError(t, other.Unlock())
}
