package kv

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"

	"google.golang.org/protobuf/encoding/protowire"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/state/txindex"
)

// Page selects matching transactions in block order. Number starts at 1.
type Page struct {
	Number     int
	Size       int
	Descending bool
}

// pageCollector counts every match but keeps only the positions that can still
// belong to the page. Memory grows with the depth of the page, not the matches.
type pageCollector struct {
	page    Page
	keep    int
	total   int
	matches []eventMatch
}

func newPageCollector(page Page) *pageCollector {
	c := &pageCollector{page: page}
	// A page past the largest possible total selects nothing.
	if page.Number > 0 && page.Size > 0 && page.Number <= math.MaxInt/page.Size {
		c.keep = page.Number * page.Size
	}
	return c
}

func (c *pageCollector) add(match eventMatch) {
	c.total++
	if c.keep == 0 {
		return
	}
	c.matches = append(c.matches, match)
	if len(c.matches)-c.keep >= c.keep {
		c.trim()
	}
}

func (c *pageCollector) trim() {
	slices.SortFunc(c.matches, func(a, b eventMatch) int {
		order := cmp.Or(cmp.Compare(a.height, b.height), cmp.Compare(a.index, b.index), cmp.Compare(a.hash, b.hash))
		if c.page.Descending {
			return -order
		}
		return order
	})
	c.matches = c.matches[:min(len(c.matches), c.keep)]
}

// loadPage reads the receipts of the collected page and returns them with the
// total number of matches. When returnCancelErr is true (SearchFilter), a
// canceled context returns the context error; otherwise (Search/SearchPage) it
// stops early and returns any results loaded so far with nil error.
func (txi *TxIndex) loadPage(ctx context.Context, c *pageCollector, returnCancelErr bool) ([]*abci.TxResult, int, error) {
	if err := ctx.Err(); err != nil {
		if returnCancelErr {
			return nil, 0, err
		}
		return nil, c.total, nil
	}
	c.trim()
	selected := c.matches[min(len(c.matches), max(0, c.keep-c.page.Size)):]
	results := make([]*abci.TxResult, 0, len(selected))
	for _, match := range selected {
		if err := ctx.Err(); err != nil {
			if returnCancelErr {
				return nil, 0, err
			}
			return results, c.total, nil
		}
		result, err := txi.Get([]byte(match.hash))
		if err != nil {
			return nil, 0, fmt.Errorf("failed to get Tx{%X}: %w", match.hash, err)
		}
		// Indexing can move a repeated transaction after the match was counted.
		if match.matchesReceipt(result) {
			results = append(results, result)
		}
	}
	if returnCancelErr {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
	}
	return results, c.total, nil
}

// receiptPosition reads the position of a stored receipt without decoding its
// transaction or events. It returns nil if the receipt does not exist.
func (txi *TxIndex) receiptPosition(hash []byte) (*abci.TxResult, error) {
	if len(hash) == 0 {
		return nil, txindex.ErrorEmptyHash
	}
	raw, err := txi.store.Get(hash)
	if err != nil {
		panic(err)
	}
	if raw == nil {
		return nil, nil
	}
	position := new(abci.TxResult)
	for len(raw) > 0 {
		field, wireType, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return nil, fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		raw = raw[n:]
		if wireType == protowire.VarintType {
			var value uint64
			value, n = protowire.ConsumeVarint(raw)
			switch field {
			case 1:
				position.Height = int64(value)
			case 2:
				position.Index = uint32(value)
			}
		} else {
			n = protowire.ConsumeFieldValue(field, wireType, raw)
		}
		if n < 0 {
			return nil, fmt.Errorf("error reading TxResult: %v", protowire.ParseError(n))
		}
		raw = raw[n:]
	}
	return position, nil
}
