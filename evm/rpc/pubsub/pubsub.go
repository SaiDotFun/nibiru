// Copyright (c) 2023-2024 Nibi, Inc.
package pubsub

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
)

// subscriberBuffer is the number of events a subscriber can fall behind before
// it loses some. It is slightly more than the 200 events that the node keeps per
// subscription by default.
const subscriberBuffer = 256

type UnsubscribeFunc func()

// EventBus manages topics and subscriptions. A "topic" is a named channel of
// communication. A "subscription" is the action taken by a subscriber to express
// interest in receiving messages broadcasted from a specific topic.
type EventBus interface {
	// AddTopic: Adds a new topic with the specified name and message source
	AddTopic(name string, src <-chan coretypes.ResultEvent) error
	// RemoveTopic: Removes the specified topic and all its related data,
	// ensuring clean up of resources.
	RemoveTopic(name string)
	Subscribe(name string) (<-chan coretypes.ResultEvent, UnsubscribeFunc, error)
	Topics() []string
}

// memEventBus is an implemention of the `EventBus` interface.
type memEventBus struct {
	topics          map[string]<-chan coretypes.ResultEvent
	topicsMux       *sync.RWMutex
	subscribers     map[string]map[uint64]*subscriber
	subscribersMux  *sync.RWMutex
	currentUniqueID uint64
	logger          log.Logger
}

type subscriber struct {
	ch      chan<- coretypes.ResultEvent
	dropped int // events lost since the channel was last ready
}

// NewEventBus returns a fresh imlpemention of `memEventBus`, which implements
// the `EventBus` interface for managing Ethereum topics and subscriptions.
func NewEventBus(logger log.Logger) EventBus {
	return &memEventBus{
		topics:         make(map[string]<-chan coretypes.ResultEvent),
		topicsMux:      new(sync.RWMutex),
		subscribers:    make(map[string]map[uint64]*subscriber),
		subscribersMux: new(sync.RWMutex),
		logger:         logger,
	}
}

// GenUniqueID atomically increments and returns a unique identifier for a new subscriber.
// This ID is used internally to manage subscriber-specific channels.
func (m *memEventBus) GenUniqueID() uint64 {
	return atomic.AddUint64(&m.currentUniqueID, 1)
}

// Topics returns a list of all topics currently managed by the EventBus. The
// list is safe for concurrent access and is a snapshot of current topic names.
func (m *memEventBus) Topics() (topics []string) {
	m.topicsMux.RLock()
	defer m.topicsMux.RUnlock()

	topics = make([]string, 0, len(m.topics))
	for topicName := range m.topics {
		topics = append(topics, topicName)
	}

	return topics
}

// AddTopic adds a new topic with the specified name and message source
func (m *memEventBus) AddTopic(name string, src <-chan coretypes.ResultEvent) error {
	m.topicsMux.RLock()
	_, ok := m.topics[name]
	m.topicsMux.RUnlock()

	if ok {
		return fmt.Errorf("topic already registered")
	}

	m.topicsMux.Lock()
	m.topics[name] = src
	m.topicsMux.Unlock()

	go m.publishTopic(name, src)

	return nil
}

// RemoveTopic: Removes the specified topic and closes its subscribers.
func (m *memEventBus) RemoveTopic(name string) {
	m.topicsMux.Lock()
	defer m.topicsMux.Unlock()
	delete(m.topics, name)
	m.closeAllSubscribers(name)
}

// Subscribe attempts to create a subscription to the specified topic. It returns
// a channel to receive messages, a function to unsubscribe, and an error if the
// topic does not exist.
func (m *memEventBus) Subscribe(name string) (<-chan coretypes.ResultEvent, UnsubscribeFunc, error) {
	// Hold the topic, so that it is not removed before the subscriber is added.
	m.topicsMux.RLock()
	defer m.topicsMux.RUnlock()

	if _, ok := m.topics[name]; !ok {
		return nil, nil, fmt.Errorf("topic not found: %s", name)
	}

	ch := make(chan coretypes.ResultEvent, subscriberBuffer)
	m.subscribersMux.Lock()
	defer m.subscribersMux.Unlock()

	id := m.GenUniqueID()
	if _, ok := m.subscribers[name]; !ok {
		m.subscribers[name] = make(map[uint64]*subscriber)
	}
	m.subscribers[name][id] = &subscriber{ch: ch}

	unsubscribe := func() {
		m.subscribersMux.Lock()
		defer m.subscribersMux.Unlock()
		delete(m.subscribers[name], id)
	}

	return ch, unsubscribe, nil
}

func (m *memEventBus) publishTopic(name string, src <-chan coretypes.ResultEvent) {
	for {
		msg, ok := <-src
		if !ok {
			m.topicsMux.Lock()
			defer m.topicsMux.Unlock()
			// A new topic may already use the name of a removed one.
			if m.topics[name] == src {
				delete(m.topics, name)
				m.closeAllSubscribers(name)
			}
			return
		}
		m.publishAllSubscribers(name, msg)
	}
}

// closeAllSubscribers closes all subscriber channels associated with the
// specified topic and removes the topic from the subscribers map. This function
// is typically called when a topic is deleted or no longer available to ensure
// all resources are released properly and to prevent goroutine leaks. It ensures
// thread-safe execution by locking around the operation.
func (m *memEventBus) closeAllSubscribers(name string) {
	m.subscribersMux.Lock()
	defer m.subscribersMux.Unlock()

	subscribers := m.subscribers[name]
	delete(m.subscribers, name)
	// #nosec G705
	for _, sub := range subscribers {
		close(sub.ch)
	}
}

// publishAllSubscribers sends a message to all subscribers of the specified
// topic. It uses a non-blocking send operation to deliver the message to
// subscriber channels. If a subscriber's channel is not ready to receive the
// message (i.e., the channel is full), the message is skipped for that
// subscriber to avoid blocking the publisher. It logs when a subscriber starts
// to lose events and how many it lost, not each event.
func (m *memEventBus) publishAllSubscribers(name string, msg coretypes.ResultEvent) {
	m.subscribersMux.Lock()
	defer m.subscribersMux.Unlock()
	subscribers := m.subscribers[name]
	// #nosec G705
	for id, sub := range subscribers {
		select {
		case sub.ch <- msg:
			if sub.dropped > 0 {
				m.logger.Error("event subscriber lost events", "topic", name, "subscriber", id, "events", sub.dropped)
				sub.dropped = 0
			}
		default:
			if sub.dropped == 0 {
				m.logger.Error("event subscriber is full, dropping events", "topic", name, "subscriber", id)
			}
			sub.dropped++
		}
	}
}
