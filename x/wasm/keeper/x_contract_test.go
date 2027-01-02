package keeper

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func TestXCallbackAuthority(t *testing.T) {
	actor := sdk.AccAddress("registered")
	ctx := sdk.Context{}.WithContext(t.Context())
	called := false
	apply := func(sdk.Context, json.RawMessage) error { called = true; return nil }
	require.Error(t, DispatchXMessage(ctx, actor, nil))
	ctx = ctx.WithValue(callbackKey{}, callback{actor, apply, sdk.NewEventManager()})
	require.Error(t, DispatchXMessage(ctx, sdk.AccAddress("nested"), nil))
	require.False(t, called)
	require.NoError(t, DispatchXMessage(ctx, actor, nil))
	require.True(t, called)
}
