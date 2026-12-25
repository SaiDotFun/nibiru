package pubsub

import (
	"bytes"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	rpccore "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"

	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
)

// subscribeAndPublish: Helper function used to perform concurrent subscription
// and publishing actions. It concurrently subscribes multiple clients to the
// specified topic and simultanesouly sends an empty message to the topic channel
// for each subscription.
func subscribeAndPublish(t *testing.T, eb EventBus, topic string, topicChan chan rpccore.ResultEvent) {
	var (
		wg               sync.WaitGroup
		subscribersCount = 50
		emptyMsg         = rpccore.ResultEvent{}
	)
	for i := 0; i < subscribersCount; i++ {
		wg.Add(1)
		// concurrently subscribe to the topic
		go func() {
			defer wg.Done()
			_, _, err := eb.Subscribe(topic)
			require.NoError(t, err)
		}()

		// send events to the topic
		wg.Add(1)
		go func() {
			defer wg.Done()
			topicChan <- emptyMsg
		}()
	}
	wg.Wait()
}

type SuitePubsub struct {
	testutil.LogRoutingSuite
}

func TestPubsub(t *testing.T) {
	suite.Run(t, new(SuitePubsub))
}

func (s *SuitePubsub) TestAddTopic() {
	q := NewEventBus(cmtlog.NewNopLogger())
	// dummy vars
	topicA := "guard"
	topicB := "cream"

	s.NoError(q.AddTopic(topicA, make(<-chan rpccore.ResultEvent)))
	s.NoError(q.AddTopic(topicB, make(<-chan rpccore.ResultEvent)))
	s.Error(q.AddTopic(topicB, make(<-chan rpccore.ResultEvent)))

	topics := q.Topics()
	sort.Strings(topics) // cream should be first
	s.Require().EqualValues([]string{topicB, topicA}, topics)
}

func (s *SuitePubsub) TestSubscribe() {
	q := NewEventBus(cmtlog.NewNopLogger())

	// dummy vars
	topicA := "0xfoo"
	topicB := "blockchain"

	srcA := make(chan rpccore.ResultEvent)
	err := q.AddTopic(topicA, srcA)
	s.NoError(err)

	srcB := make(chan rpccore.ResultEvent)
	err = q.AddTopic(topicB, srcB)
	s.NoError(err)

	// subscriber channels
	subChanA, _, err := q.Subscribe(topicA)
	s.NoError(err)
	subChanB1, _, err := q.Subscribe(topicB)
	s.NoError(err)
	subChanB2, _, err := q.Subscribe(topicB)
	s.NoError(err)

	wg := new(sync.WaitGroup)
	wg.Add(4)

	emptyMsg := rpccore.ResultEvent{}
	go func() {
		defer wg.Done()
		msg := <-subChanA
		log.Println(topicA+":", msg)
		s.EqualValues(emptyMsg, msg)
	}()

	go func() {
		defer wg.Done()
		msg := <-subChanB1
		log.Println(topicB+":", msg)
		s.EqualValues(emptyMsg, msg)
	}()

	go func() {
		defer wg.Done()
		msg := <-subChanB2
		log.Println(topicB+"2:", msg)
		s.EqualValues(emptyMsg, msg)
	}()

	go func() {
		defer wg.Done()

		time.Sleep(time.Second)

		close(srcA)
		close(srcB)
	}()

	wg.Wait()
	time.Sleep(time.Second)
}

// TestConcurrentSubscribeAndPublish: Stress tests the module to make sure that
// operations are handled properly under concurrent access.
func (s *SuitePubsub) TestConcurrentSubscribeAndPublish() {
	var (
		wg        sync.WaitGroup
		eb        = NewEventBus(cmtlog.NewNopLogger())
		topicName = "topic-name"
		topicCh   = make(chan rpccore.ResultEvent)
		runsCount = 5
	)

	err := eb.AddTopic(topicName, topicCh)
	s.Require().NoError(err)

	for i := 0; i < runsCount; i++ {
		subscribeAndPublish(s.T(), eb, topicName, topicCh)
	}

	// close channel to make test end
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(2 * time.Second)
		close(topicCh)
	}()

	wg.Wait()
}

// numbered returns an event that can be told apart from others.
func numbered(i int) rpccore.ResultEvent {
	return rpccore.ResultEvent{Query: strconv.Itoa(i)}
}

func (s *SuitePubsub) TestBurst() {
	var logged bytes.Buffer
	bus := NewEventBus(cmtlog.NewTMLogger(&logged)).(*memEventBus)
	src := make(chan rpccore.ResultEvent)
	s.Require().NoError(bus.AddTopic("txs", src))
	events, _, err := bus.Subscribe("txs")
	s.Require().NoError(err)

	// Nobody reads yet. The publisher takes all events, also those over the limit.
	const over = 3
	for i := range subscriberBuffer + over {
		select {
		case src <- numbered(i):
		case <-time.After(10 * time.Second):
			s.Require().Fail("the publisher is blocked")
		}
	}
	s.Require().Eventually(func() bool {
		bus.subscribersMux.Lock()
		defer bus.subscribersMux.Unlock()
		for _, sub := range bus.subscribers["txs"] {
			return sub.dropped == over
		}
		return false
	}, 10*time.Second, time.Millisecond)
	for i := range subscriberBuffer {
		s.Require().Equal(numbered(i), <-events)
	}
	last := numbered(subscriberBuffer + over)
	src <- last
	s.Require().Equal(last, <-events)

	close(src)
	_, open := <-events // closed by the publisher, which has then stopped logging
	s.Require().False(open)
	s.Require().Equal(1, strings.Count(logged.String(), "event subscriber is full, dropping events"))
	s.Require().Contains(logged.String(), fmt.Sprintf("events=%d", over))
}

// A topic that is added again right after its removal keeps its subscribers.
func (s *SuitePubsub) TestAddTopicAfterRemove() {
	bus := NewEventBus(cmtlog.NewNopLogger())
	for i := range 200 {
		src := make(chan rpccore.ResultEvent)
		s.Require().NoError(bus.AddTopic("txs", src))
		events, _, err := bus.Subscribe("txs")
		s.Require().NoError(err)
		src <- numbered(i)
		event, open := <-events
		s.Require().True(open, "closed by the removal of the earlier topic")
		s.Require().Equal(numbered(i), event)

		bus.RemoveTopic("txs")
		close(src)
		_, open = <-events
		s.Require().False(open)
	}
}
