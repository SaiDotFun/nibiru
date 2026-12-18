package keeper_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

type batchRouter map[string]baseapp.GRPCQueryHandler

func (r batchRouter) Route(path string) baseapp.GRPCQueryHandler { return r[path] }

func multiRequest(t *testing.T, data []byte) []byte {
	t.Helper()
	b, err := json.Marshal(map[string][]byte{"query_multi": data})
	require.NoError(t, err)
	return b
}

func TestMultiQuerier(t *testing.T) {
	key := sdk.NewKVStoreKey("test")
	ctx := testutil.DefaultContext(key, sdk.NewTransientStoreKey("transient"))
	router := batchRouter{
		"a": func(child sdk.Context, req abci.RequestQuery) (abci.ResponseQuery, error) {
			store := child.KVStore(key)
			require.Nil(t, store.Get([]byte("k")))
			store.Set([]byte("k"), []byte("v"))
			child.EventManager().EmitEvent(sdk.NewEvent("discard"))
			return abci.ResponseQuery{Value: req.Data}, nil
		},
		"b": func(_ sdk.Context, _ abci.RequestQuery) (abci.ResponseQuery, error) {
			return abci.ResponseQuery{}, errors.New("private details")
		},
		"c": func(_ sdk.Context, _ abci.RequestQuery) (abci.ResponseQuery, error) {
			t.Fatal("disallowed route executed")
			return abci.ResponseQuery{}, nil
		},
	}
	allowed := keeper.AcceptedStargateQueries{"a": nil, "b": nil, "d": nil}
	query := keeper.MultiQuerier(keeper.AcceptListStargateProtoQuerier(allowed, router))

	// Each item has a path in field 1 and optional request bytes in field 2.
	const echo = "\x0a\x06\x0a\x01a\x12\x01x"
	const empty = "\x0a\x03\x0a\x01a"
	const failure = "\x0a\x03\x0a\x01b"
	const denied = "\x0a\x03\x0a\x01c"
	const missing = "\x0a\x03\x0a\x01d"
	response, err := query(ctx, multiRequest(t, []byte(echo+failure+denied+missing+empty+echo)))
	require.NoError(t, err)
	const ok = "\x0a\x03\x0a\x01x"
	const unsupported = "\x0a\x0d\x12\x0bunsupported"
	require.Equal(t, ok+"\x0a\x0e\x12\x0cquery_failed"+unsupported+unsupported+"\x0a\x02\x0a\x00"+ok, string(response))
	require.Nil(t, ctx.KVStore(key).Get([]byte("k")))
	require.Empty(t, ctx.EventManager().Events())
}

func TestMultiQuerierLimits(t *testing.T) {
	ctx := testutil.DefaultContext(sdk.NewKVStoreKey("test"), sdk.NewTransientStoreKey("transient"))
	calls := 0
	query := keeper.MultiQuerier(func(ctx sdk.Context, _ *wvm.StargateQuery) ([]byte, error) {
		calls++
		ctx.GasMeter().ConsumeGas(1, "batch")
		return nil, nil
	})
	item := []byte("\x0a\x03\x0a\x01a")
	for _, invalid := range [][]byte{
		[]byte("{}"), []byte(`{"query_multi":"!"}`), multiRequest(t, []byte{10}),
		multiRequest(t, []byte{10, 1, 10}), multiRequest(t, []byte{18, 0}),
		multiRequest(t, bytes.Repeat(item, 257)),
	} {
		_, err := query(ctx, invalid)
		require.Error(t, err)
	}
	require.Zero(t, calls)
	result, err := query(ctx, multiRequest(t, []byte{}))
	require.NoError(t, err)
	require.Empty(t, result)
	_, err = query(ctx, multiRequest(t, bytes.Repeat(item, 256)))
	require.NoError(t, err)
	require.Equal(t, 256, calls)
	require.PanicsWithValue(t, sdk.ErrorOutOfGas{Descriptor: "batch"}, func() {
		_, _ = query(ctx.WithGasMeter(sdk.NewGasMeter(1)), multiRequest(t, bytes.Repeat(item, 2)))
	})

	large := keeper.MultiQuerier(func(_ sdk.Context, _ *wvm.StargateQuery) ([]byte, error) {
		return make([]byte, 1<<19), nil
	})
	_, err = large(ctx, multiRequest(t, bytes.Repeat(item, 2)))
	require.ErrorContains(t, err, "1 MiB")
}

func TestMultiQuerierRejectsReentry(t *testing.T) {
	ctx := testutil.DefaultContext(sdk.NewKVStoreKey("test"), sdk.NewTransientStoreKey("transient"))
	request := multiRequest(t, []byte("\x0a\x03\x0a\x01a"))
	var query keeper.CustomQuerier
	query = keeper.MultiQuerier(func(child sdk.Context, _ *wvm.StargateQuery) ([]byte, error) {
		// Follow the gRPC router's SDK context round trip and the Wasm query cache.
		nested, _ := sdk.UnwrapSDKContext(sdk.WrapSDKContext(child)).CacheContext()
		_, err := query(nested, multiRequest(t, []byte{}))
		require.ErrorContains(t, err, "nested query_multi")
		return nil, err
	})
	response, err := query(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "\x0a\x0e\x12\x0cquery_failed", string(response))
	_, err = query(ctx, multiRequest(t, []byte{}))
	require.NoError(t, err)
}
