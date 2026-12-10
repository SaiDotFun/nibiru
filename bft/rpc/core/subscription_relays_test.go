package core

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestLiveFilterUnsubscribeStopsBlockedRelay(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bus := types.NewEventBus()
	require.NoError(t, bus.Start())
	t.Cleanup(func() { require.NoError(t, bus.Stop()) })
	env := &Environment{EventBus: bus, Config: *cfg.DefaultRPCConfig(), Logger: log.NewNopLogger()}
	conn := &blockedSubscriptionConn{ctx: ctx, writing: make(chan struct{}, 1)}
	const filter = `{"blocks":true}`
	request := &rpctypes.Context{
		JSONReq: &rpctypes.RPCRequest{ID: rpctypes.JSONRPCIntID(1)},
		WSConn:  conn,
	}
	_, err := env.Subscribe(request, nil, json.RawMessage(filter), false)
	require.NoError(t, err)
	for i := range 2 {
		require.NoError(t, bus.PublishEventNewBlockEvents(types.EventDataNewBlockEvents{
			Height: int64(i + 1), Time: time.Now(),
		}))
	}
	select {
	case <-conn.writing:
	case <-time.After(3 * time.Second):
		t.Fatal("old relay never attempted a write")
	}
	unsubscribed := make(chan error, 1)
	go func() {
		_, err := env.Unsubscribe(request, nil, json.RawMessage(filter), false)
		unsubscribed <- err
	}()
	select {
	case err := <-unsubscribed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("unsubscribe did not cancel the blocked relay")
	}

	_, err = env.Subscribe(request, nil, json.RawMessage(filter), false)
	require.NoError(t, err)
	_, err = env.UnsubscribeAll(request)
	require.NoError(t, err)
	select {
	case <-conn.writing:
		t.Fatal("old relay attempted another write after unsubscribe")
	default:
	}
}

type blockedSubscriptionConn struct {
	ctx     context.Context
	writing chan struct{}
}

func (c *blockedSubscriptionConn) Context() context.Context                    { return c.ctx }
func (*blockedSubscriptionConn) GetRemoteAddr() string                         { return "test" }
func (*blockedSubscriptionConn) TryWriteRPCResponse(rpctypes.RPCResponse) bool { return false }
func (c *blockedSubscriptionConn) WriteRPCResponse(ctx context.Context, _ rpctypes.RPCResponse) error {
	c.writing <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}
