// Copyright (c) 2023-2024 Nibi, Inc.
package jsonrpc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pkgerrors "github.com/pkg/errors"

	tmjson "github.com/NibiruChain/nibiru/v2/bft/libs/json"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmpubsub "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub"
	tmquery "github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/rpc/pubsub"
)

var (
	txEventsQuery  = cmttypes.QueryForEvent(cmttypes.EventTx).String()
	evmEventsQuery = tmquery.MustParse(fmt.Sprintf("%s='%s' AND %s.%s='%s'",
		cmttypes.EventTypeKey,
		cmttypes.EventTx,
		sdk.EventTypeMessage,
		sdk.AttributeKeyModule, evm.ModuleName)).String()
	headerEventsQuery = cmttypes.QueryForEvent(cmttypes.EventNewBlockHeader).String()
	blockEventsQuery  = cmttypes.QueryForEvent(cmttypes.EventNewBlock).String()

	// nodeQueries are all queries that an EventSubscriber sends to the node.
	nodeQueries = []string{txEventsQuery, evmEventsQuery, headerEventsQuery, blockEventsQuery}
)

// subscribeTimeout limits the wait for the node to confirm a subscription.
var subscribeTimeout = 10 * time.Second

// firstSubscribeID keeps the IDs of subscribe requests apart from those that
// WSClient gives to other requests, which count up from zero.
const firstSubscribeID = 1 << 30

// The pause between rounds of renewals grows from minRenewPause to maxRenewPause
// while the node refuses them.
const (
	minRenewPause = time.Second
	maxRenewPause = 30 * time.Second
)

var (
	errAlreadySubscribed = errors.New("the node already sends the events of this query")
	errNoConfirmation    = errors.New("no confirmation from the node")
	errTopicClosed       = errors.New("the topic is closed")
)

// subscribeID returns the ID of the nth subscribe request. It contains the
// query, because the node cancels a subscription by request ID.
func subscribeID(n int64, query string) (rpctypes.JSONRPCIntID, error) {
	i := slices.Index(nodeQueries, query)
	if i < 0 {
		return 0, fmt.Errorf("unknown query: %s", query)
	}
	return rpctypes.JSONRPCIntID(firstSubscribeID + int(n)*len(nodeQueries) + i), nil
}

// subscribeQuery returns the query of a subscribe request. It reports false for
// the ID of any other request.
func subscribeQuery(id any) (string, bool) {
	n, ok := id.(rpctypes.JSONRPCIntID)
	if !ok || n < firstSubscribeID {
		return "", false
	}
	return nodeQueries[int(n-firstSubscribeID)%len(nodeQueries)], true
}

// topicStart is the first subscription of a query while the node confirms it.
type topicStart struct {
	done chan struct{} // closed once err is set
	err  error
}

// EventSubscriber creates subscriptions, processes events and broadcasts them to the
// subscription which match the subscription criteria using the Tendermint's RPC
// client.
type EventSubscriber struct {
	Logger     log.Logger
	Ctx        context.Context
	TmWSClient *rpcclient.WSClient

	// light client mode
	LightMode bool

	Index      FilterIndex
	TopicChans map[string]chan<- coretypes.ResultEvent
	IndexMux   *sync.RWMutex

	// Channels
	Install   chan *Subscription // install filter for event notification
	Uninstall chan *Subscription // remove filter for event notification
	EventBus  pubsub.EventBus

	startsMux sync.Mutex
	starts    map[string]*topicStart // by query

	lastSubscribeID atomic.Int64
	confirmations   sync.Map // request ID -> chan error

	lostMux sync.Mutex
	// lost has the queries to subscribe again. The value is true if the node
	// canceled the subscription, and false if the connection was lost.
	lost  map[string]bool
	renew chan struct{} // signals that lost has entries
}

// NewEventSubscriber creates a new manager that listens for event on the given mux,
// parses and filters them. It uses the all map to retrieve filter changes. The
// work loop holds its own index that is used to forward events to filters.
//
// The returned manager has a loop that needs to be stopped with the Stop function
// or by stopping the given mux.
func NewEventSubscriber(
	logger log.Logger,
	tmWSClient *rpcclient.WSClient,
) *EventSubscriber {
	index := make(FilterIndex)
	for i := filters.UnknownSubscription; i < filters.LastIndexSubscription; i++ {
		index[i] = make(map[gethrpc.ID]*Subscription)
	}

	es := &EventSubscriber{
		Logger:     logger,
		Ctx:        context.Background(),
		TmWSClient: tmWSClient,
		LightMode:  false,
		Index:      index,
		TopicChans: make(map[string]chan<- coretypes.ResultEvent, len(index)),
		IndexMux:   new(sync.RWMutex),
		Install:    make(chan *Subscription),
		Uninstall:  make(chan *Subscription),
		EventBus:   pubsub.NewEventBus(logger),
		lost:       make(map[string]bool),
		renew:      make(chan struct{}, 1),
	}
	// The node forgets the subscriptions of a lost connection.
	tmWSClient.AddOnReconnect(func() { es.renewTopics(false, es.EventBus.Topics()...) })

	go es.EventLoop()
	go es.consumeEvents()
	go es.renewLoop()
	return es
}

// WithContext sets a new context to the EventSystem. This is required to set a timeout context when
// a new filter is intantiated.
func (es *EventSubscriber) WithContext(ctx context.Context) {
	es.Ctx = ctx
}

// subscribe adds sub to the events of its query. It starts again if the topic is
// closed meanwhile, because the last other filter was uninstalled.
func (es *EventSubscriber) subscribe(sub *Subscription) (_ *Subscription, unsubFn pubsub.UnsubscribeFunc, err error) {
	for range 3 {
		unsubFn, err = es.trySubscribe(sub)
		if err == nil {
			return sub, unsubFn, nil
		}
		if !errors.Is(err, errTopicClosed) {
			break
		}
	}
	return nil, nil, err
}

// trySubscribe starts the topic of sub or joins it. For the first subscription
// of a query, it returns once the node has confirmed that it sends the events.
func (es *EventSubscriber) trySubscribe(sub *Subscription) (pubsub.UnsubscribeFunc, error) {
	es.startsMux.Lock()
	start, starting := es.starts[sub.Event]
	if !starting && !slices.Contains(es.EventBus.Topics(), sub.Event) {
		start = &topicStart{done: make(chan struct{})}
		if es.starts == nil {
			es.starts = make(map[string]*topicStart)
		}
		es.starts[sub.Event] = start
		es.startsMux.Unlock()

		unsubFn, err := es.startTopic(sub)

		es.startsMux.Lock()
		delete(es.starts, sub.Event)
		es.startsMux.Unlock()
		start.err = err
		close(start.done)
		if err != nil {
			return nil, err
		}
		return es.leaveTopic(sub, unsubFn), nil
	}
	es.startsMux.Unlock()

	if starting {
		<-start.done
		if start.err != nil {
			return nil, start.err
		}
	}
	// Locked, so that the last other subscription does not close the topic before
	// this one is in the index.
	es.IndexMux.Lock()
	defer es.IndexMux.Unlock()
	eventCh, unsubFn, err := es.EventBus.Subscribe(sub.Event)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errTopicClosed, err)
	}
	es.Index[sub.Typ][sub.Id] = sub
	sub.EventCh = eventCh
	return es.leaveTopic(sub, unsubFn), nil
}

// leaveTopic extends unsubFn to remove sub from the index. The topic stays open
// until a filter that uses it is uninstalled and no other subscription is left.
func (es *EventSubscriber) leaveTopic(sub *Subscription, unsubFn pubsub.UnsubscribeFunc) pubsub.UnsubscribeFunc {
	return func() {
		unsubFn()
		es.IndexMux.Lock()
		defer es.IndexMux.Unlock()
		delete(es.Index[sub.Typ], sub.Id)
	}
}

// startTopic installs the topic before it asks the node for the events, because
// an event without a topic is dropped.
func (es *EventSubscriber) startTopic(sub *Subscription) (pubsub.UnsubscribeFunc, error) {
	switch sub.Typ {
	case filters.LogsSubscription, filters.BlocksSubscription, filters.PendingTransactionsSubscription:
	default:
		return nil, fmt.Errorf("invalid filter subscription type %d", sub.Typ)
	}

	es.Install <- sub
	<-sub.Installed

	eventCh, unsubFn, err := es.EventBus.Subscribe(sub.Event)
	if err == nil {
		err = es.subscribeToNode(sub.Event, es.TmWSClient.Send)
	}
	// The node may be subscribed since a request that this client gave up on.
	if errors.Is(err, errAlreadySubscribed) {
		err = nil
	}
	if err != nil {
		es.removeTopic(sub)
		if errors.Is(err, errNoConfirmation) {
			// The node may still subscribe, but nobody uses the events.
			es.unsubscribeFromNode(sub.Event)
		}
		return nil, pkgerrors.Wrapf(err, "failed to subscribe to query: %s", sub.Event)
	}
	sub.EventCh = eventCh
	return unsubFn, nil
}

// subscribeToNode waits until the node has confirmed the subscription.
func (es *EventSubscriber) subscribeToNode(
	query string, send func(context.Context, rpctypes.RPCRequest) error,
) error {
	ctx, cancel := context.WithTimeout(context.Background(), subscribeTimeout)
	defer cancel()

	id, err := subscribeID(es.lastSubscribeID.Add(1), query)
	if err != nil {
		return err
	}
	request, err := rpctypes.MapToRequest(id, "subscribe", map[string]any{"query": query})
	if err != nil {
		return err
	}
	confirmation := make(chan error, 1)
	es.confirmations.Store(id, confirmation)
	defer es.confirmations.Delete(id)

	if err := send(ctx, request); err != nil {
		return err
	}
	select {
	case err := <-confirmation:
		return err
	case <-ctx.Done():
		return fmt.Errorf("%w within %s", errNoConfirmation, subscribeTimeout)
	}
}

// unsubscribeFromNode gives up after a second, because the event connection may
// be down.
func (es *EventSubscriber) unsubscribeFromNode(query string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := es.TmWSClient.Unsubscribe(ctx, query); err != nil {
		es.Logger.Error("failed to unsubscribe from query", "query", query, "error", err.Error())
	}
}

// markLost adds queries to es.lost.
func (es *EventSubscriber) markLost(canceled bool, queries ...string) {
	es.lostMux.Lock()
	defer es.lostMux.Unlock()
	for _, query := range queries {
		es.lost[query] = es.lost[query] || canceled
	}
}

// renewTopics makes renewLoop subscribe to the queries again. It does not block.
func (es *EventSubscriber) renewTopics(canceled bool, queries ...string) {
	es.markLost(canceled, queries...)
	select {
	case es.renew <- struct{}{}:
	default:
	}
}

// renewLoop subscribes to lost queries again until the node has confirmed them.
// It doubles the pause after each failed round.
func (es *EventSubscriber) renewLoop() {
	pause := minRenewPause
	var retry <-chan time.Time // nil unless a renewal failed
	for {
		select {
		case <-es.renew:
			pause = minRenewPause
		case <-retry:
		case <-es.TmWSClient.Quit():
			return
		}
		es.lostMux.Lock()
		lost := es.lost
		es.lost = make(map[string]bool)
		es.lostMux.Unlock()

		retry = nil
		for query, canceled := range lost {
			if err := es.renewTopic(query, canceled); err != nil {
				es.Logger.Error("failed to renew subscription", "query", query, "retry_after", pause, "error", err.Error())
				es.markLost(canceled, query)
				retry = time.After(pause)
			}
		}
		if retry != nil {
			pause = min(2*pause, maxRenewPause)
		}

		select {
		case <-time.After(minRenewPause):
		case <-es.TmWSClient.Quit():
			return
		}
	}
}

// renewTopic subscribes to the query again if its topic is open. The node keeps
// a canceled subscription registered until the client unsubscribes.
func (es *EventSubscriber) renewTopic(query string, canceled bool) error {
	err := es.subscribeToNode(query, func(ctx context.Context, request rpctypes.RPCRequest) error {
		// Locked, so that these requests are sent before the one to unsubscribe if
		// the topic is closed meanwhile. The lock blocks filters, hence the short
		// limit.
		es.IndexMux.RLock()
		defer es.IndexMux.RUnlock()
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if canceled {
			if err := es.TmWSClient.Unsubscribe(ctx, query); err != nil {
				return err
			}
		}
		if _, open := es.TopicChans[query]; !open {
			return errTopicClosed
		}
		return es.TmWSClient.Send(ctx, request)
	})
	// After a cancellation, "already subscribed" may refer to the old subscription.
	if errors.Is(err, errTopicClosed) || errors.Is(err, errAlreadySubscribed) && !canceled {
		return nil
	}
	return err
}

// confirm passes the node's first reply to a subscribe request on. It reports
// false for any other reply.
func (es *EventSubscriber) confirm(reply rpctypes.RPCResponse) bool {
	confirmation, ok := es.confirmations.LoadAndDelete(reply.ID)
	if !ok {
		return false
	}
	var err error
	if reply.Error != nil {
		err = reply.Error
		if strings.Contains(err.Error(), tmpubsub.ErrAlreadySubscribed.Error()) {
			err = errAlreadySubscribed
		}
	}
	confirmation.(chan error) <- err
	return true
}

// removeTopic undoes the installation of a topic that the node did not confirm.
func (es *EventSubscriber) removeTopic(sub *Subscription) {
	es.IndexMux.Lock()
	defer es.IndexMux.Unlock()
	delete(es.Index[sub.Typ], sub.Id)
	es.closeTopic(sub.Event)
}

// closeTopic requires es.IndexMux.
func (es *EventSubscriber) closeTopic(event string) {
	if ch, ok := es.TopicChans[event]; ok {
		es.EventBus.RemoveTopic(event)
		close(ch)
		delete(es.TopicChans, event)
	}
}

// SubscribeLogs creates a subscription that will write all logs matching the
// given criteria to the given logs channel. Default value for the from and to
// block is "latest". If the fromBlock > toBlock an error is returned.
func (es *EventSubscriber) SubscribeLogs(crit filters.FilterCriteria) (*Subscription, pubsub.UnsubscribeFunc, error) {
	var from, to gethrpc.BlockNumber
	if crit.FromBlock == nil {
		from = gethrpc.LatestBlockNumber
	} else {
		from = gethrpc.BlockNumber(crit.FromBlock.Int64())
	}
	if crit.ToBlock == nil {
		to = gethrpc.LatestBlockNumber
	} else {
		to = gethrpc.BlockNumber(crit.ToBlock.Int64())
	}

	switch {
	// only interested in new mined logs, mined logs within a specific block range, or
	// logs from a specific block number to new mined blocks
	case (from == gethrpc.LatestBlockNumber && to == gethrpc.LatestBlockNumber),
		(from >= 0 && to >= 0 && to >= from),
		(from >= 0 && to == gethrpc.LatestBlockNumber):

		// Create a subscription that will write all logs matching the
		// given criteria to the given logs channel.
		sub := &Subscription{
			Id:        gethrpc.NewID(),
			Typ:       filters.LogsSubscription,
			Event:     evmEventsQuery,
			logsCrit:  crit,
			Created:   time.Now().UTC(),
			Logs:      make(chan []*gethcore.Log),
			Installed: make(chan struct{}, 1),
			ErrCh:     make(chan error, 1),
		}
		return es.subscribe(sub)

	default:
		return nil, nil, fmt.Errorf("invalid from and to block combination: from > to (%d > %d)", from, to)
	}
}

// SubscribeNewHeads subscribes to new block headers events.
func (es *EventSubscriber) SubscribeNewHeads() (*Subscription, pubsub.UnsubscribeFunc, error) {
	return es.subscribeBlocks(headerEventsQuery)
}

// SubscribeNewBlocks includes the events needed to construct Ethereum headers.
func (es *EventSubscriber) SubscribeNewBlocks() (*Subscription, pubsub.UnsubscribeFunc, error) {
	return es.subscribeBlocks(blockEventsQuery)
}

func (es *EventSubscriber) subscribeBlocks(query string) (*Subscription, pubsub.UnsubscribeFunc, error) {
	sub := &Subscription{
		Id:        gethrpc.NewID(),
		Typ:       filters.BlocksSubscription,
		Event:     query,
		Created:   time.Now().UTC(),
		Headers:   make(chan *gethcore.Header),
		Installed: make(chan struct{}, 1),
		ErrCh:     make(chan error, 1),
	}
	return es.subscribe(sub)
}

// SubscribePendingTxs subscribes to new pending transactions events from the mempool.
func (es *EventSubscriber) SubscribePendingTxs() (*Subscription, pubsub.UnsubscribeFunc, error) {
	sub := &Subscription{
		Id:        gethrpc.NewID(),
		Typ:       filters.PendingTransactionsSubscription,
		Event:     txEventsQuery,
		Created:   time.Now().UTC(),
		Hashes:    make(chan []common.Hash),
		Installed: make(chan struct{}, 1),
		ErrCh:     make(chan error, 1),
	}
	return es.subscribe(sub)
}

type FilterIndex map[filters.Type]map[gethrpc.ID]*Subscription

// EventLoop (un)installs filters and processes mux events.
func (es *EventSubscriber) EventLoop() {
	for {
		select {
		case f := <-es.Install:
			es.IndexMux.Lock()
			es.Index[f.Typ][f.Id] = f
			ch := make(chan coretypes.ResultEvent)
			if err := es.EventBus.AddTopic(f.Event, ch); err != nil {
				es.Logger.Error("failed to add event topic to event bus", "topic", f.Event, "error", err.Error())
			} else {
				es.TopicChans[f.Event] = ch
			}
			es.IndexMux.Unlock()
			close(f.Installed)
		case f := <-es.Uninstall:
			es.IndexMux.Lock()
			delete(es.Index[f.Typ], f.Id)

			var channelInUse bool
			// #nosec G705
			for _, sub := range es.Index[f.Typ] {
				if sub.Event == f.Event {
					channelInUse = true
					break
				}
			}

			// remove topic only when channel is not used by other subscriptions
			if !channelInUse {
				es.unsubscribeFromNode(f.Event)
				es.closeTopic(f.Event)
			}

			es.IndexMux.Unlock()
			close(f.ErrCh)
		}
	}
}

func (es *EventSubscriber) consumeEvents() {
	for {
		for rpcResp := range es.TmWSClient.ResponsesCh {
			var ev coretypes.ResultEvent

			confirmed := es.confirm(rpcResp)
			if rpcResp.Error != nil {
				// A pause here would delay the events of all subscriptions.
				if !confirmed {
					es.Logger.Error("the node reported an error on the event connection", "error", rpcResp.Error.Error())
					// An error after the first reply means a canceled subscription.
					if query, ok := subscribeQuery(rpcResp.ID); ok {
						es.renewTopics(true, query)
					}
				}
				continue
			} else if err := tmjson.Unmarshal(rpcResp.Result, &ev); err != nil {
				es.Logger.Error("failed to JSON unmarshal ResponsesCh result event", "error", err.Error())
				continue
			}

			if len(ev.Query) == 0 {
				// skip empty responses
				continue
			}

			es.IndexMux.RLock()
			ch, ok := es.TopicChans[ev.Query]
			if !ok {
				es.IndexMux.RUnlock()
				es.Logger.Debug("channel for subscription not found", "topic", ev.Query)
				es.Logger.Debug("list of available channels", "channels", es.EventBus.Topics())
				continue
			}

			// gracefully handle lagging subscribers
			t := time.NewTimer(time.Second)
			select {
			case <-t.C:
				es.Logger.Error("dropped event during lagging subscription", "topic", ev.Query)
			case ch <- ev:
			}
			t.Stop()
			// Held until here, so that the channel is not closed during the send.
			es.IndexMux.RUnlock()
		}

		time.Sleep(time.Second)
	}
}

func MakeSubscription(id, event string) *Subscription {
	return &Subscription{
		Id:        gethrpc.ID(id),
		Typ:       filters.LogsSubscription,
		Event:     event,
		Created:   time.Now(),
		Logs:      make(chan []*gethcore.Log),
		Hashes:    make(chan []common.Hash),
		Headers:   make(chan *gethcore.Header),
		Installed: make(chan struct{}),
		EventCh:   make(chan coretypes.ResultEvent),
		ErrCh:     make(chan error),
	}
}
