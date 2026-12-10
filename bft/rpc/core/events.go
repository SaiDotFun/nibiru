package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	cmtpubsub "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub"
	cmtquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query/syntax"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
)

const maxQueryLength = cmtquery.MaxQueryLength

// Formatting adds at most two spaces per predicate and operator, plus optional
// parentheses for grouped OR terms. Doubling the raw cap covers both the
// 32-condition boolean grammar and longer legacy flat conjunctions.
const maxUnsubscribeQueryLength = 2 * maxQueryLength

// Subscribe for events via WebSocket.
// More: https://docs.cometbft.com/v0.38.x/rpc/#/Websocket/subscribe
func (env *Environment) Subscribe(ctx *rpctypes.Context, query *string, filter json.RawMessage, slim bool) (*ctypes.ResultSubscribe, error) {
	addr := ctx.RemoteAddr()

	switch {
	case env.EventBus.NumClients() >= env.Config.MaxSubscriptionClients:
		return nil, fmt.Errorf("max_subscription_clients %d reached", env.Config.MaxSubscriptionClients)
	case env.EventBus.NumClientSubscriptions(addr) >= env.Config.MaxSubscriptionsPerClient:
		return nil, fmt.Errorf("max_subscriptions_per_client %d reached", env.Config.MaxSubscriptionsPerClient)
	}

	q, err := subscriptionQuery(query, filter, slim, false)
	if err != nil {
		return nil, err
	}
	key := q.String()
	live, structured := q.(eventsearch.LiveFilter)
	compiled, isSlim := q.(slimSubscription)
	filtered := structured || isSlim
	relayCtx, release, err := env.subscriptionRelays.reserve(ctx, key, filtered)
	if err != nil {
		return nil, err
	}
	env.Logger.Debug("Subscribe to events", "remote", addr)

	subCtx, cancel := context.WithTimeout(relayCtx, SubscribeTimeout)
	defer cancel()

	sub, err := env.EventBus.Subscribe(subCtx, addr, q, env.Config.SubscriptionBufferSize)
	if err != nil {
		release()
		return nil, err
	}

	closeIfSlow := env.Config.CloseOnSlowClient

	// Capture the current ID, since it can change in the future.
	subscriptionID := ctx.JSONReq.ID
	releaseMetrics := func() {}
	if observer, ok := ctx.WSConn.(interface{ TrackSubscription() func() }); ok {
		releaseMetrics = observer.TrackSubscription()
	}
	go func() {
		defer release()
		defer releaseMetrics()
		for {
			if relayCtx.Err() != nil {
				return
			}
			select {
			case <-relayCtx.Done():
				return
			case msg := <-sub.Out():
				var result any
				if filtered {
					var frame *ctypes.ResultFilteredEvents
					if isSlim {
						frame = compiled.frame(msg)
					} else {
						frame = ctypes.NewResultFilteredEvents(live, msg.Data())
					}
					if frame == nil {
						continue
					}
					result = frame
				} else {
					result = &ctypes.ResultEvent{Query: *query, Data: msg.Data(), Events: msg.Events()}
				}
				resp := rpctypes.NewRPCSuccessResponse(subscriptionID, result)
				writeCtx, cancel := context.WithTimeout(relayCtx, 10*time.Second)
				err := ctx.WSConn.WriteRPCResponse(writeCtx, resp)
				cancel()
				if relayCtx.Err() != nil {
					return
				}
				if err != nil {
					env.Logger.Info("Can't write response (slow client)",
						"to", addr, "subscriptionID", subscriptionID, "err", err)

					if closeIfSlow {
						unsubCtx, cancel := context.WithTimeout(relayCtx, SubscribeTimeout)
						_ = env.EventBus.Unsubscribe(unsubCtx, addr, q)
						cancel()
						var (
							err  = errors.New("subscription was canceled (reason: slow client)")
							resp = rpctypes.RPCServerError(subscriptionID, err)
						)
						if !ctx.WSConn.TryWriteRPCResponse(resp) {
							env.Logger.Info("Can't write response (slow client)",
								"to", addr, "subscriptionID", subscriptionID, "err", err)
						}
						return
					}
				}
			case <-sub.Canceled():
				if sub.Err() != cmtpubsub.ErrUnsubscribed {
					var reason string
					if sub.Err() == nil {
						reason = "CometBFT exited"
					} else {
						reason = sub.Err().Error()
					}
					var (
						err  = fmt.Errorf("subscription was canceled (reason: %s)", reason)
						resp = rpctypes.RPCServerError(subscriptionID, err)
					)
					if !ctx.WSConn.TryWriteRPCResponse(resp) {
						env.Logger.Info("Can't write response (slow client)",
							"to", addr, "subscriptionID", subscriptionID, "err", err)
					}
				}
				return
			}
		}
	}()

	result := &ctypes.ResultSubscribe{}
	if filtered {
		result.Query = key
	}
	return result, nil
}

// Unsubscribe from events via WebSocket.
// More: https://docs.cometbft.com/v0.38.x/rpc/#/Websocket/unsubscribe
func (env *Environment) Unsubscribe(ctx *rpctypes.Context, query *string, filter json.RawMessage, slim bool) (*ctypes.ResultUnsubscribe, error) {
	addr := ctx.RemoteAddr()
	q, err := subscriptionQuery(query, filter, slim, true)
	if err != nil {
		return nil, err
	}
	env.Logger.Debug("Unsubscribe from events", "remote", addr)
	err = env.EventBus.Unsubscribe(context.Background(), addr, q)
	if err != nil {
		return nil, err
	}
	env.subscriptionRelays.stop(ctx.WSConn, q.String())
	return &ctypes.ResultUnsubscribe{}, nil
}

// UnsubscribeAll from all events via WebSocket.
// More: https://docs.cometbft.com/v0.38.x/rpc/#/Websocket/unsubscribe_all
func (env *Environment) UnsubscribeAll(ctx *rpctypes.Context) (*ctypes.ResultUnsubscribe, error) {
	addr := ctx.RemoteAddr()
	env.Logger.Debug("Unsubscribe from all", "remote", addr)
	err := env.EventBus.UnsubscribeAll(context.Background(), addr)
	if err != nil {
		return nil, err
	}
	env.subscriptionRelays.stop(ctx.WSConn, "")
	return &ctypes.ResultUnsubscribe{}, nil
}

func subscriptionQuery(query *string, filter json.RawMessage, slim, unsubscribe bool) (cmtpubsub.Query, error) {
	if (query == nil) == (filter == nil) {
		return nil, errors.New("provide exactly one of query or filter")
	}
	if filter != nil {
		if slim {
			return nil, errors.New("slim requires a string query")
		}
		return eventsearch.ParseLiveFilter(filter)
	}
	parse := ParseSubscriptionQuery
	if unsubscribe {
		parse = ParseUnsubscribeQuery
	}
	q, err := parse(*query)
	if err != nil || !slim {
		return q, err
	}
	live, err := eventsearch.CompileLiveFilter(q.Expression())
	if err != nil {
		return nil, err
	}
	return slimSubscription{LiveFilter: live, query: q.String()}, nil
}

// ParseSubscriptionQuery bounds the supplied spelling of a string query.
func ParseSubscriptionQuery(query string) (*cmtquery.Query, error) {
	if len(query) > maxQueryLength {
		return nil, errors.New("maximum query length exceeded")
	}
	return parseSubscriptionQuery(query)
}

// ParseUnsubscribeQuery also accepts canonical keys that grew during formatting.
func ParseUnsubscribeQuery(query string) (*cmtquery.Query, error) {
	if len(query) <= maxQueryLength {
		return parseSubscriptionQuery(query)
	}
	if len(query) <= maxUnsubscribeQueryLength {
		q, err := parseSubscriptionQuery(query)
		if err == nil && q.String() == query {
			return q, nil
		}
	}
	return nil, errors.New("maximum query length exceeded")
}

func parseSubscriptionQuery(query string) (*cmtquery.Query, error) {
	expr, err := syntax.ParseSubscription(query)
	if err != nil {
		return nil, fmt.Errorf("failed to parse query: %w", err)
	}
	q, err := cmtquery.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse query: %w", err)
	}
	return q, nil
}
