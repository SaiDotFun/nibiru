package core

import (
	"context"
	"fmt"
	"sync"

	cmtpubsub "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
)

// subscriptionRelays tracks delivery separately from the event bus, which
// identifies subscriptions by query rather than by JSON-RPC request ID.
type subscriptionRelays struct {
	mu     sync.Mutex
	active map[rpctypes.WSRPCConnection]map[string]*subscriptionRelay
}

type subscriptionRelay struct {
	id        any
	exclusive bool
	cancel    context.CancelFunc
	done      chan struct{}
}

func (r *subscriptionRelays) reserve(ctx *rpctypes.Context, key string, exclusive bool) (context.Context, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	conn := ctx.WSConn
	relays := r.active[conn]
	id := ctx.JSONReq.ID
	for _, relay := range relays {
		if relay.id == id && (exclusive || relay.exclusive) {
			return nil, nil, fmt.Errorf("subscription ID %v is already active on this connection", id)
		}
	}
	if relays[key] != nil {
		return nil, nil, cmtpubsub.ErrAlreadySubscribed
	}
	if r.active == nil {
		r.active = make(map[rpctypes.WSRPCConnection]map[string]*subscriptionRelay)
	}
	if relays == nil {
		relays = make(map[string]*subscriptionRelay)
		r.active[conn] = relays
	}
	relayCtx, cancel := context.WithCancel(ctx.Context())
	relay := &subscriptionRelay{id: id, exclusive: exclusive, cancel: cancel, done: make(chan struct{})}
	relays[key] = relay
	return relayCtx, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(relays, key)
		if len(relays) == 0 {
			delete(r.active, conn)
		}
		cancel()
		close(relay.done)
	}, nil
}

// stop waits until no further frames can enter the connection's FIFO write
// queue. Frames already queued precede the unsubscribe acknowledgment.
func (r *subscriptionRelays) stop(conn rpctypes.WSRPCConnection, key string) {
	r.mu.Lock()
	var done []<-chan struct{}
	for activeKey, relay := range r.active[conn] {
		if key == "" || key == activeKey {
			relay.cancel()
			done = append(done, relay.done)
		}
	}
	r.mu.Unlock()
	for _, relayDone := range done {
		<-relayDone
	}
}
