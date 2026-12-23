package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
)

func (env *Environment) eventSearchRPC(ctx *rpctypes.Context, filter *eventsearch.Filter, cursor string, limit int) (*eventsearch.ObjectPage, error) {
	// The cursor belongs to the exact filter, so the filter is sent unchanged.
	params := func(int64) map[string]any {
		return map[string]any{"filter": filter, "cursor": cursor, "limit": limit}
	}
	finish := func(page *eventsearch.ObjectPage) error {
		page.Events, page.Coverage = orEmpty(page.Events), orEmpty(page.Coverage)
		for _, r := range page.Coverage {
			if r.MaxHeight > env.BlockStore.Height() {
				return fmt.Errorf("the search service searched up to height %d, above the node", r.MaxHeight)
			}
		}
		return nil
	}
	var heights heightRange
	if filter != nil {
		heights = heightRange{filter.MinHeight, filter.MaxHeight}
	}
	return search(ctx.Context(), env, "event_search", heights, params, finish, func() (*eventsearch.ObjectPage, error) {
		page, err := env.EventSearch(ctx, filter, cursor, limit)
		if err != nil {
			return nil, err
		}
		events := make([]eventsearch.ObjectEvent, len(page.Events))
		for i, e := range page.Events {
			events[i] = e.Object()
		}
		return &eventsearch.ObjectPage{Events: events, NextCursor: page.NextCursor, Coverage: page.Coverage}, nil
	})
}

// EventSearch returns individual events from indexed ABCI block results.
func (env *Environment) EventSearch(ctx *rpctypes.Context, filter *eventsearch.Filter, cursor string, limit int) (eventsearch.Page, error) {
	if filter == nil {
		return eventsearch.Page{}, errors.New("event_search requires a filter")
	}
	if env.EventIndex == nil {
		return eventsearch.Page{}, fmt.Errorf("event search %w", errSearchDisabled)
	}
	searchCtx, cancel := context.WithTimeout(ctx.Context(), 5*time.Second)
	defer cancel()
	return env.EventIndex.Search(searchCtx, *filter, cursor, limit)
}
