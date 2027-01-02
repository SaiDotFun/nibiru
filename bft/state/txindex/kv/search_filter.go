package kv

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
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
// groups against the stored transaction. Each group must match one event. It
// returns one page and the total number of matches.
func (txi *TxIndex) SearchFilter(ctx context.Context, filter SearchFilter, page Page) ([]*abci.TxResult, int, error) {
	prefix, err := filter.candidatePrefix()
	if err != nil {
		return nil, 0, err
	}

	matches := newPageCollector(page)
	if filter.Hash != "" {
		hashText := filter.Hash
		if strings.HasPrefix(hashText, "0x") || strings.HasPrefix(hashText, "0X") {
			hashText = hashText[2:]
		}
		hash, err := hex.DecodeString(hashText)
		if err != nil || len(hash) != tmhash.Size {
			return nil, 0, errors.New("transaction hash must be a 32-byte hexadecimal string")
		}
		if err := txi.addIfMatches(filter, hash, matches); err != nil {
			return nil, 0, err
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		return txi.loadPage(ctx, matches, true)
	}

	seen := make(map[string]struct{})
	if prefix != nil {
		if err := txi.addSearchMatches(ctx, filter, prefix, seen, matches); err != nil {
			return nil, 0, err
		}
		return txi.loadPage(ctx, matches, true)
	}

	for height := filter.MinHeight; ; height++ {
		if err := txi.addSearchMatches(ctx, filter, startKey(types.TxHeightKey, height), seen, matches); err != nil {
			return nil, 0, err
		}
		if height == filter.MaxHeight {
			return txi.loadPage(ctx, matches, true)
		}
	}
}

func (txi *TxIndex) addSearchMatches(ctx context.Context, filter SearchFilter, prefix []byte, seen map[string]struct{}, matches *pageCollector) error {
	nextStart, end := prefixRange(prefix)
	batch := make([][]byte, 0, cursorBatchSize)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch = batch[:0]
		var lastKey []byte
		err := func() error {
			it, err := txi.store.Iterator(nextStart, end)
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
				batch = append(batch, bytes.Clone(hash))
				if len(batch) == cursorBatchSize {
					lastKey = bytes.Clone(it.Key())
					break
				}
			}
			return it.Error()
		}()
		if err != nil {
			return err
		}
		for _, hash := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := txi.addIfMatches(filter, hash, matches); err != nil {
				return err
			}
		}
		if lastKey == nil {
			return nil
		}
		nextStart = append(lastKey, 0)
		if end != nil && bytes.Compare(nextStart, end) >= 0 {
			return nil
		}
	}
}

// addIfMatches decodes the whole receipt only when the filter has event groups.
func (txi *TxIndex) addIfMatches(filter SearchFilter, hash []byte, matches *pageCollector) error {
	load := txi.receiptPosition
	if len(filter.Events) > 0 {
		load = txi.Get
	}
	tx, err := load(hash)
	if err != nil {
		return err
	}
	if filter.matches(tx) {
		matches.add(eventMatch{hash: string(hash), height: tx.Height, index: tx.Index})
	}
	return nil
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
