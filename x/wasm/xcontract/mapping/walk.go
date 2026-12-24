// Package mapping converts the state of the Go staking, slashing,
// distribution, gov, tokenfactory and bank stores into the storage records of
// the contracts that replace them, in the layouts those contracts publish in
// their src/state.rs. Bank, staking and gov keep the Go keys and bytes.
//
// Each module mapper walks its store once in key order and hands each
// contract record to a Sink as soon as it is built, so memory stays bounded
// by per-validator and per-denom totals, never by the number of accounts.
// Every key must match a prefix in the module's inventory; any other key is
// an error. Derived indexes are checked against their primary records and
// left for the contract to rebuild.
package mapping

import (
	"bytes"
	"fmt"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Action says what happens to the records under a prefix.
type Action string

const (
	// Copy: the record keeps its Go key and value bytes in the contract.
	Copy Action = "copy"
	// Move: the record becomes a contract record in another form, at Target.
	Move Action = "move"
	// Keep: the record stays in the host's store; the contract never owns it.
	Keep Action = "keep"
	// Check: a derived index. Each entry is checked against its primary
	// record; the contract keeps its own index.
	Check Action = "check"
	// Drop: not carried into the contract. Meaning says why.
	Drop Action = "drop"
)

// Prefix describes one key prefix of a Go module store.
type Prefix struct {
	Key     []byte
	Exact   bool   // the key is exactly Key, not a prefix of longer keys
	Name    string // Go key layout after the prefix
	Action  Action
	Meaning string
	Target  string // contract storage name it maps to, for Move

	handle func(rest, value []byte) error
}

// Inventory lists every prefix of every mapped module, in store order.
func Inventory() map[string][]Prefix {
	return map[string][]Prefix{
		"bank":         (&bankMapper{}).prefixes(),
		"staking":      (&stakingMapper{}).prefixes(),
		"slashing":     (&slashingMapper{}).prefixes(),
		"distribution": (&distrMapper{}).prefixes(),
		"gov":          (&govMapper{}).prefixes(),
		"tokenfactory": (&tfMapper{}).prefixes(),
		"evidence":     evidencePrefixes(nil),
	}
}

// walk streams store in key order and dispatches each record to the
// longest matching prefix. A key with no matching prefix is an error.
func walk(module string, store storetypes.KVStore, table []Prefix) error {
	it := store.Iterator(nil, nil)
	defer it.Close()
	for ; it.Valid(); it.Next() {
		key, value := it.Key(), it.Value()
		p := match(table, key)
		if p == nil {
			return fmt.Errorf("%s: unknown key %x", module, key)
		}
		if err := p.handle(key[len(p.Key):], value); err != nil {
			return fmt.Errorf("%s: %s key %x: %w", module, p.Target+p.Name, key, err)
		}
	}
	return nil
}

func match(table []Prefix, key []byte) *Prefix {
	var best *Prefix
	for i := range table {
		p := &table[i]
		if p.Exact && !bytes.Equal(key, p.Key) {
			continue
		}
		if !p.Exact && (len(key) <= len(p.Key) || !bytes.HasPrefix(key, p.Key)) {
			continue
		}
		if best == nil || len(p.Key) > len(best.Key) {
			best = p
		}
	}
	return best
}

// joinKey rebuilds a full key from its prefix and the rest, in new memory.
func joinKey(prefix, rest []byte) []byte {
	return append(append(make([]byte, 0, len(prefix)+len(rest)), prefix...), rest...)
}
