package kv

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"strings"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/tmhash"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// SearchFilter finds transactions by hash, height, and groups of event attributes.
type SearchFilter struct {
	Hash      string             `json:"hash,omitempty"`
	MinHeight int64              `json:"min_height,omitempty"`
	MaxHeight int64              `json:"max_height,omitempty"`
	Events    []EventGroupFilter `json:"events,omitempty"`
}

// EventGroupFilter requires one transaction event to satisfy every attribute predicate.
type EventGroupFilter struct {
	Type       string                        `json:"type"`
	Attributes []eventsearch.AttributeFilter `json:"attributes,omitempty"`
}

const maxHeightScan = 10_000

// SearchFilter selects candidates from the existing KV index and verifies event
// groups against the stored transaction. Each group must match one event.
func (txi *TxIndex) SearchFilter(ctx context.Context, filter SearchFilter) ([]*abci.TxResult, error) {
	prefix, err := filter.candidatePrefix()
	if err != nil {
		return nil, err
	}

	matches := make([]*abci.TxResult, 0)
	if filter.Hash != "" {
		hashText := filter.Hash
		if strings.HasPrefix(hashText, "0x") || strings.HasPrefix(hashText, "0X") {
			hashText = hashText[2:]
		}
		hash, err := hex.DecodeString(hashText)
		if err != nil || len(hash) != tmhash.Size {
			return nil, errors.New("transaction hash must be a 32-byte hexadecimal string")
		}
		tx, err := txi.Get(hash)
		if err != nil {
			return nil, err
		}
		if filter.matches(tx) {
			matches = append(matches, tx)
		}
		return matches, ctx.Err()
	}

	seen := make(map[string]struct{})
	if prefix != nil {
		err := txi.appendSearchMatches(ctx, filter, prefix, seen, &matches)
		return matches, err
	}

	for height := filter.MinHeight; ; height++ {
		if err := txi.appendSearchMatches(ctx, filter, startKey(types.TxHeightKey, height), seen, &matches); err != nil {
			return nil, err
		}
		if height == filter.MaxHeight {
			return matches, nil
		}
	}
}

func (txi *TxIndex) appendSearchMatches(ctx context.Context, filter SearchFilter, prefix []byte, seen map[string]struct{}, matches *[]*abci.TxResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	it, err := dbm.IteratePrefix(txi.store, prefix)
	if err != nil {
		return err
	}
	defer it.Close()
	for ; it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		hash := it.Value()
		if _, ok := seen[string(hash)]; ok {
			continue
		}
		seen[string(hash)] = struct{}{}
		tx, err := txi.Get(hash)
		if err != nil {
			return err
		}
		if filter.matches(tx) {
			*matches = append(*matches, tx)
		}
	}
	return it.Error()
}

func (f SearchFilter) matches(tx *abci.TxResult) bool {
	return tx != nil && tx.Height >= f.MinHeight && (f.MaxHeight == 0 || tx.Height <= f.MaxHeight) &&
		f.matchesEvents(tx.Result.Events)
}

func (f SearchFilter) candidatePrefix() ([]byte, error) {
	if f.MinHeight < 0 || f.MaxHeight < 0 || (f.MaxHeight > 0 && f.MinHeight > f.MaxHeight) {
		return nil, errors.New("invalid transaction height range")
	}
	var exact, presence []byte
	for i, group := range f.Events {
		if group.Type == "" {
			return nil, fmt.Errorf("event group %d requires a type", i)
		}
		if err := eventsearch.ValidateAttributes(group.Attributes); err != nil {
			return nil, fmt.Errorf("event group %d: %w", i, err)
		}
		for _, attr := range group.Attributes {
			key := group.Type + "." + attr.Key
			if key == types.TxHashKey || key == types.TxHeightKey {
				return nil, fmt.Errorf("event attribute %q is reserved", key)
			}
			if attr.Eq != nil && exact == nil {
				if f.MinHeight > 0 && f.MinHeight == f.MaxHeight {
					exact = startKey(key, *attr.Eq, f.MinHeight)
				} else {
					exact = startKey(key, *attr.Eq)
				}
			}
			if presence == nil {
				presence = startKey(key)
			}
		}
	}
	if exact != nil {
		return exact, nil
	}
	if presence != nil {
		return presence, nil
	}
	if f.Hash == "" && (f.MinHeight == 0 || f.MaxHeight == 0 || f.MaxHeight-f.MinHeight >= maxHeightScan) {
		return nil, fmt.Errorf("structured transaction search without an indexed attribute or hash requires a height range of at most %d blocks", maxHeightScan)
	}
	return nil, nil
}

func (f SearchFilter) matchesEvents(events []abci.Event) bool {
	for _, group := range f.Events {
		anyMatch := false
		for _, event := range events {
			if event.Type != group.Type {
				continue
			}
			// Transaction search uses the existing transaction index, whose
			// searchable set is limited to attributes marked for indexing.
			indexed := make([]abci.EventAttribute, 0, len(event.Attributes))
			for _, attr := range event.Attributes {
				if attr.Index {
					indexed = append(indexed, attr)
				}
			}
			if eventsearch.MatchesAttributes(indexed, group.Attributes) {
				anyMatch = true
				break
			}
		}
		if !anyMatch {
			return false
		}
	}
	return true
}
