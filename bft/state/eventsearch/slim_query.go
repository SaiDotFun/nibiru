package eventsearch

import (
	"fmt"
	"slices"
	"strings"

	"github.com/NibiruChain/nibiru/v2/bft/libs/pubsub/query/syntax"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// CompileLiveFilter converts a parsed subscription query to event selectors.
// Each branch must select attributes on a single event.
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

		dot := strings.LastIndexByte(cond.Tag, '.')
		if dot <= 0 || dot == len(cond.Tag)-1 {
			return Filter{}, fmt.Errorf("slim query condition %s requires an event type and attribute", cond)
		}
		typ := cond.Tag[:dot]
		if entry.Type != "" && entry.Type != typ {
			return Filter{}, fmt.Errorf("slim query condition %s spans event types %q and %q in one branch", cond, entry.Type, typ)
		}
		entry.Type = typ
		attr := AttributeFilter{Key: cond.Tag[dot+1:]}
		switch {
		case cond.Op == syntax.TExists:
			attr.Exists = true
		case cond.Op == syntax.TEq && cond.Arg.Type == syntax.TString:
			value := cond.Arg.Value()
			attr.Eq = &value
		default:
			return Filter{}, fmt.Errorf("slim query condition %s requires string equality or EXISTS", cond)
		}
		if len(entry.Attributes) == maxLiveAttributes {
			return Filter{}, fmt.Errorf("slim query condition %s exceeds the limit of %d attributes per branch", cond, maxLiveAttributes)
		}
		entry.Attributes = append(entry.Attributes, attr)
	}
	if entry.Type == "" {
		return Filter{}, fmt.Errorf("slim query branch %q requires an event attribute", branch.String())
	}
	return entry, nil
}
