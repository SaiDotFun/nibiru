package eventsearch

import (
	"fmt"
	"slices"
	"strings"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query/syntax"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// CompileLiveFilter converts a parsed subscription query to event selectors.
// Each branch must identify a message kind and select one event attribute.
func CompileLiveFilter(expr syntax.Expr) (LiveFilter, error) {
	branches, err := liveQueryBranches(expr)
	if err != nil {
		return LiveFilter{}, err
	}
	filter := LiveFilter{Any: make([]Filter, 0, len(branches))}
	for _, branch := range branches {
		entry, err := compileLiveBranch(branch)
		if err != nil {
			return LiveFilter{}, err
		}
		filter.Any = append(filter.Any, entry)
	}
	return filter, filter.Validate()
}

// Bound each intermediate expansion before distributing AND over OR.
func liveQueryBranches(expr syntax.Expr) ([]syntax.Query, error) {
	op := expr.Operator()
	if op == 0 {
		return []syntax.Query{expr.Conjunction()}, nil
	}
	var branches []syntax.Query
	if op == syntax.TAnd {
		branches = []syntax.Query{nil}
	}
	for _, term := range expr.Terms() {
		next, err := liveQueryBranches(term)
		if err != nil {
			return nil, err
		}
		if op == syntax.TOr {
			if len(branches)+len(next) > maxLiveEntries {
				return nil, fmt.Errorf("slim query allows at most %d branches", maxLiveEntries)
			}
			branches = append(branches, next...)
		} else {
			if len(branches)*len(next) > maxLiveEntries {
				return nil, fmt.Errorf("slim query allows at most %d branches", maxLiveEntries)
			}
			product := make([]syntax.Query, 0, len(branches)*len(next))
			for _, left := range branches {
				for _, right := range next {
					product = append(product, slices.Concat(left, right))
				}
			}
			branches = product
		}
	}
	return branches, nil
}

func compileLiveBranch(branch syntax.Query) (Filter, error) {
	var entry Filter
	var kind string
	for _, cond := range branch {
		switch cond.Tag {
		case types.EventTypeKey:
			if cond.Op != syntax.TEq || cond.Arg.Type != syntax.TString {
				return Filter{}, fmt.Errorf("slim query condition %s requires equality to 'Tx' or 'NewBlockEvents'", cond)
			}
			value := cond.Arg.Value()
			if kind != "" && kind != value {
				return Filter{}, fmt.Errorf("slim query condition %s conflicts with tm.event = '%s'", cond, kind)
			}
			kind = value
			switch kind {
			case types.EventTx:
				entry.Phases = []string{PhaseTx}
			case types.EventNewBlockEvents:
				entry.Phases = []string{PhaseBeginBlock, PhaseEndBlock}
			default:
				return Filter{}, fmt.Errorf("slim query does not support condition %s", cond)
			}
			continue
		case types.TxHeightKey, types.BlockHeightKey, types.TxHashKey:
			return Filter{}, fmt.Errorf("slim query does not support condition %s", cond)
		}

		typ, key, ok := strings.Cut(cond.Tag, ".")
		if !ok || typ == "" || key == "" {
			return Filter{}, fmt.Errorf("slim query condition %s requires an event type and attribute", cond)
		}
		if strings.Contains(key, ".") {
			return Filter{}, fmt.Errorf("slim query condition %s has an ambiguous tag; use exactly one dot", cond)
		}
		if key == "mode" {
			return Filter{}, fmt.Errorf("slim query condition %s can match a block phase marker", cond)
		}
		// EXISTS and equality to an empty string can match an event type in
		// the regular query grammar even when the attribute is absent.
		if cond.Op != syntax.TEq || cond.Arg.Type != syntax.TString || cond.Arg.Value() == "" {
			return Filter{}, fmt.Errorf("slim query condition %s requires equality to a nonempty quoted string", cond)
		}
		if entry.Type != "" {
			return Filter{}, fmt.Errorf("slim query condition %s adds a second attribute predicate; regular subscriptions can match those predicates across events", cond)
		}
		value := cond.Arg.Value()
		entry.Type = typ
		entry.Attributes = []AttributeFilter{{Key: key, Eq: &value}}
	}
	if entry.Type == "" {
		return Filter{}, fmt.Errorf("slim query branch %q requires an event attribute", branch.String())
	}
	if kind == "" {
		return Filter{}, fmt.Errorf("slim query branch %q requires tm.event = 'Tx' or 'NewBlockEvents'", branch.String())
	}
	return entry, nil
}
