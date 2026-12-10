package core

import (
	"slices"
	"strconv"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

type slimSubscription struct {
	eventsearch.LiveFilter
	query string
}

func (s slimSubscription) String() string { return "slim:" + strconv.Quote(s.query) }

func (s slimSubscription) Matches(events map[string][]string) (bool, error) {
	kinds := events[types.EventTypeKey]
	for _, entry := range s.Any {
		attr := entry.Attributes[0]
		if slices.Contains(kinds, slimEntryKind(entry)) && slices.Contains(events[entry.Type+"."+attr.Key], *attr.Eq) {
			return true, nil
		}
	}
	return false, nil
}

func slimEntryKind(entry eventsearch.Filter) string {
	if entry.Phases[0] == eventsearch.PhaseTx {
		return types.EventTx
	}
	return types.EventNewBlockEvents
}

func (s slimSubscription) frame(msg pubsub.Message) *ctypes.ResultFilteredEvents {
	data := msg.Data()
	kinds := msg.Events()[types.EventTypeKey]
	if len(kinds) <= 1 {
		return ctypes.NewResultFilteredEvents(s.LiveFilter, data)
	}

	// The event bus appends the built-in kind after any application values
	// under tm.event. The regular matcher checks every value on the message.
	var live eventsearch.LiveFilter
	for _, entry := range s.Any {
		if slices.Contains(kinds, slimEntryKind(entry)) {
			entry.Phases = nil
			live.Any = append(live.Any, entry)
		}
	}
	if block, ok := data.(types.EventDataNewBlock); ok {
		projected := types.EventDataNewBlockEvents{Events: block.ResultFinalizeBlock.Events}
		if block.Block != nil {
			projected.Height, projected.Time = block.Block.Height, block.Block.Time.UTC()
		}
		data = projected
	}
	return ctypes.NewResultFilteredEvents(live, data)
}
