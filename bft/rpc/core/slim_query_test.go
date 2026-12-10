package core

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	ctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func TestSlimSubscriptionMatchesSingleEvents(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 17))
	qualifiers := []string{"", "tm.event='Tx' AND ", "tm.event='NewBlockEvents' AND "}
	for range 1000 {
		input := fmt.Sprintf("(%s(trade.a='%d' OR trade.b EXISTS) AND trade.c='%d') OR (%sorder.id='%d')",
			qualifiers[rng.IntN(3)], rng.IntN(3), rng.IntN(3), qualifiers[rng.IntN(3)], rng.IntN(3))
		legacy, err := ParseSubscriptionQuery(input)
		require.NoError(t, err)
		sub, err := subscriptionQuery(&input, nil, true, false)
		require.NoError(t, err)
		slim := sub.(slimSubscription)
		wire, err := json.Marshal(slim.LiveFilter)
		require.NoError(t, err)
		structured, err := eventsearch.ParseLiveFilter(wire)
		require.NoError(t, err)

		var events []abci.Event
		for range rng.IntN(9) {
			event := abci.Event{Type: []string{"trade", "order", "other"}[rng.IntN(3)]}
			// Repeated keys and split attributes exercise the difference between
			// matching a whole message and matching one event.
			for range rng.IntN(8) {
				event.Attributes = append(event.Attributes, abci.EventAttribute{
					Key: []string{"a", "b", "c", "id"}[rng.IntN(4)], Value: fmt.Sprint(rng.IntN(3)),
				})
			}
			events = append(events, event)
		}
		for _, kind := range []string{types.EventTx, types.EventNewBlockEvents} {
			var data types.TMEventData = types.EventDataNewBlockEvents{Height: 1, Events: events}
			if kind == types.EventTx {
				data = types.EventDataTx{TxResult: abci.TxResult{
					Height: 1, Tx: []byte("trade"), Result: abci.ExecTxResult{Events: events},
				}}
			}
			flattened := map[string][]string{types.EventTypeKey: {kind}}
			singleMatch := false
			for _, event := range events {
				single := map[string][]string{types.EventTypeKey: {kind}}
				for _, attr := range event.Attributes {
					key := event.Type + "." + attr.Key
					single[key] = append(single[key], attr.Value)
					flattened[key] = append(flattened[key], attr.Value)
				}
				ok, err := legacy.Matches(single)
				require.NoError(t, err)
				singleMatch = singleMatch || ok
			}
			legacyMatch, err := legacy.Matches(flattened)
			require.NoError(t, err)
			prefilterMatch, err := slim.Matches(flattened)
			require.NoError(t, err)
			var frame *ctypes.ResultFilteredEvents
			if prefilterMatch {
				frame = ctypes.NewResultFilteredEvents(slim.LiveFilter, data)
			}
			require.Equal(t, legacyMatch && singleMatch, frame != nil, "%s on %s: %v", input, kind, events)
			require.Equal(t, ctypes.NewResultFilteredEvents(structured, data), frame)
		}
	}
}
