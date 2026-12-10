package eventsearch

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	maxLiveFilterBytes = 16 * 1024
	maxLiveEntries     = 16
	maxLiveAttributes  = 16
)

// LiveFilter selects a block tick and events matching any entry.
type LiveFilter struct {
	Blocks bool     `json:"blocks,omitempty"`
	Any    []Filter `json:"any,omitempty"`
}

var _ pubsub.Query = LiveFilter{}

// ParseLiveFilter checks the request size and validates the decoded filter.
func ParseLiveFilter(raw json.RawMessage) (LiveFilter, error) {
	if len(raw) > maxLiveFilterBytes {
		return LiveFilter{}, errors.New("maximum live filter length exceeded (16 KiB)")
	}
	var wire struct {
		Blocks bool `json:"blocks"`
		Any    []*struct {
			Filter
			MinHeight json.RawMessage `json:"min_height"`
			MaxHeight json.RawMessage `json:"max_height"`
		} `json:"any"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return LiveFilter{}, fmt.Errorf("invalid live filter: %w", err)
	}
	filter := LiveFilter{Blocks: wire.Blocks, Any: make([]Filter, len(wire.Any))}
	for i, entry := range wire.Any {
		if entry == nil {
			return LiveFilter{}, fmt.Errorf("filter any[%d]: expected an object", i)
		}
		if entry.MinHeight != nil || entry.MaxHeight != nil {
			return LiveFilter{}, fmt.Errorf("filter any[%d]: height bounds are not supported", i)
		}
		filter.Any[i] = entry.Filter
	}
	return filter, filter.Validate()
}

// Validate checks the subscription limits and validates each event selector.
func (f LiveFilter) Validate() error {
	if !f.Blocks && len(f.Any) == 0 {
		return errors.New("filter requires blocks or at least one any entry")
	}
	if len(f.Any) > maxLiveEntries {
		return fmt.Errorf("filter any allows at most %d entries", maxLiveEntries)
	}
	for i, entry := range f.Any {
		switch {
		case entry.MinHeight != 0 || entry.MaxHeight != 0:
			return fmt.Errorf("filter any[%d]: height bounds are not supported", i)
		case entry.Type == "":
			return fmt.Errorf("filter any[%d]: event type is required", i)
		case len(entry.Attributes) > maxLiveAttributes:
			return fmt.Errorf("filter any[%d] allows at most %d attributes", i, maxLiveAttributes)
		}
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("filter any[%d]: %w", i, err)
		}
	}
	return nil
}

// String is the canonical subscription key used for routing and unsubscribe.
func (f LiveFilter) String() string {
	data, _ := json.Marshal(f) // LiveFilter contains only JSON-compatible fields.
	return "filter:" + string(data)
}

// Matches prefilters using the flattened map. Select checks individual events.
func (f LiveFilter) Matches(events map[string][]string) (bool, error) {
	kinds := events[types.EventTypeKey]
	block := slices.Contains(kinds, types.EventNewBlockEvents)
	if block && f.Blocks {
		return true, nil
	}
	tx := slices.Contains(kinds, types.EventTx)
	for _, entry := range f.Any {
		if !block && (!tx || (len(entry.Phases) > 0 && !slices.Contains(entry.Phases, PhaseTx))) {
			continue
		}
		// Events with no attributes have no entries in the flattened map.
		if !slices.ContainsFunc(entry.Attributes, func(attr AttributeFilter) bool {
			values, present := events[entry.Type+"."+attr.Key]
			return !present || (attr.Eq != nil && !slices.Contains(values, *attr.Eq))
		}) {
			return true, nil
		}
	}
	return false, nil
}

// Select projects each matching event once, even if several entries match.
func (f LiveFilter) Select(data types.TMEventData) []ObjectEvent {
	selected := []ObjectEvent{}
	if len(f.Any) == 0 {
		return selected
	}
	appendMatches := func(base Event, events []abci.Event, tx types.Tx, txIndex uint32) {
		for i, event := range events {
			base.EventIndex, base.Type, base.Attributes = uint32(i), event.Type, event.Attributes
			if slices.ContainsFunc(f.Any, func(entry Filter) bool { return entry.Matches(base) }) {
				if base.Phase == PhaseTx && base.TxHash == "" {
					base.TxHash = fmt.Sprintf("%X", tx.Hash())
					index := txIndex
					base.TxIndex = &index
				}
				selected = append(selected, base.Object())
			}
		}
	}
	switch data := data.(type) {
	case types.EventDataNewBlockEvents:
		begin, end := SplitBlockEvents(data.Events)
		appendMatches(Event{Height: data.Height, Phase: PhaseBeginBlock}, begin, nil, 0)
		appendMatches(Event{Height: data.Height, Phase: PhaseEndBlock}, end, nil, 0)
	case types.EventDataTx:
		appendMatches(Event{
			Height: data.Height, Phase: PhaseTx,
		}, data.Result.Events, types.Tx(data.Tx), data.Index)
	}
	return selected
}
