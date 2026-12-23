// Package difftest checks that two CommitMultiStore implementations behave the
// same. A Script is a deterministic list of multi-store blocks, a Model is the
// expected state after each of them, and a Node runs a Script on one Backend.
// CrashFS stops a Pebble database at a chosen sync point.
package difftest

import (
	"fmt"
	"math/rand"
	"sort"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Op is one write to a persistent store.
type Op struct {
	Store  string
	Key    []byte
	Value  []byte
	Delete bool
}

// Tx is a group of writes made in one cache branch. A reverted Tx is dropped.
type Tx struct {
	Ops    []Op
	Revert bool
}

// Block is everything that happens between two commits.
type Block struct {
	// Upgrades is applied by reopening the database before the block.
	Upgrades *types.StoreUpgrades
	// Restart closes and reopens the database before the block.
	Restart bool
	Txs     []Tx
}

// Script is a chain's worth of blocks. Blocks[0] commits InitialHeight.
type Script struct {
	InitialHeight int64
	InitialStores []string
	Blocks        []Block
}

// Config sets the shape of a generated Script.
type Config struct {
	Blocks        int
	Stores        int
	InitialHeight int64
	Upgrades      bool
}

// Generate returns the Script for a seed. Equal arguments give equal scripts.
func Generate(seed int64, cfg Config) Script {
	rng := rand.New(rand.NewSource(seed))
	s := Script{InitialHeight: max(cfg.InitialHeight, 1)}
	for i := 0; i < cfg.Stores; i++ {
		s.InitialStores = append(s.InitialStores, fmt.Sprintf("store%d", i))
	}
	live := append([]string{}, s.InitialStores...)
	keys := randomKeys(rng, 48)
	fresh := cfg.Stores
	for i := 0; i < cfg.Blocks; i++ {
		block := Block{Restart: i > 0 && rng.Intn(8) == 0}
		if cfg.Upgrades && i > 0 && rng.Intn(6) == 0 {
			block.Upgrades, live = randomUpgrade(rng, live, &fresh)
		}
		for n := rng.Intn(5); n > 0; n-- {
			tx := Tx{Revert: rng.Intn(5) == 0}
			for n := 1 + rng.Intn(12); n > 0; n-- {
				tx.Ops = append(tx.Ops, randomOp(rng, live, keys))
			}
			block.Txs = append(block.Txs, tx)
		}
		s.Blocks = append(s.Blocks, block)
	}
	return s
}

// randomKeys favors short keys over a small alphabet that includes 0x00 and
// 0xFF, so that prefixes, key order and escaping are exercised.
func randomKeys(rng *rand.Rand, n int) [][]byte {
	alphabet := []byte{0x00, 0x01, 'a', 0xFE, 0xFF}
	seen := map[string]bool{}
	for len(seen) < n {
		size := 1 + rng.Intn(5)
		if rng.Intn(10) == 0 {
			size = 40 + rng.Intn(80)
		}
		key := make([]byte, size)
		for i := range key {
			key[i] = alphabet[rng.Intn(len(alphabet))]
		}
		seen[string(key)] = true
	}
	return sortedKeys(seen)
}

func randomOp(rng *rand.Rand, stores []string, keys [][]byte) Op {
	op := Op{
		Store: stores[rng.Intn(len(stores))],
		Key:   keys[rng.Intn(len(keys))],
	}
	switch rng.Intn(10) {
	case 0, 1, 2:
		op.Delete = true
	case 3:
		op.Value = []byte{}
	case 4: // Few distinct values, so writes often repeat the committed one.
		op.Value = []byte{byte(rng.Intn(2))}
	case 5: // Large enough to rotate a small memtable.
		op.Value = make([]byte, 2000+rng.Intn(6000))
		_, _ = rng.Read(op.Value)
	default:
		op.Value = make([]byte, 1+rng.Intn(40))
		_, _ = rng.Read(op.Value)
	}
	return op
}

// randomUpgrade never reuses a store name: IAVL would load the old data.
func randomUpgrade(rng *rand.Rand, live []string, fresh *int) (*types.StoreUpgrades, []string) {
	name := fmt.Sprintf("store%d", *fresh)
	*fresh++
	next := append([]string{}, live...)
	i := rng.Intn(len(next))
	switch kind := rng.Intn(3); {
	case kind == 0 && len(next) > 1:
		up := &types.StoreUpgrades{Deleted: []string{next[i]}}
		return up, append(next[:i], next[i+1:]...)
	case kind == 1:
		up := &types.StoreUpgrades{Renamed: []types.StoreRename{{OldKey: next[i], NewKey: name}}}
		next[i] = name
		return up, next
	default:
		return &types.StoreUpgrades{Added: []string{name}}, append(next, name)
	}
}

// State maps store name to key to value. A mounted store is always present.
type State map[string]map[string][]byte

// Model holds the expected state after every block of a Script.
type Model struct {
	Script Script
	// Keys are all keys the Script touches, in ascending order.
	Keys   [][]byte
	states []State
}

// NewModel executes the Script on plain maps.
func NewModel(s Script) *Model {
	m := &Model{Script: s}
	state := State{}
	for _, name := range s.InitialStores {
		state[name] = map[string][]byte{}
	}
	seen := map[string]bool{}
	for _, block := range s.Blocks {
		state = state.clone()
		state.upgrade(block.Upgrades)
		for _, tx := range block.Txs {
			for _, op := range tx.Ops {
				seen[string(op.Key)] = true
			}
			if !tx.Revert {
				state.apply(tx.Ops)
			}
		}
		m.states = append(m.states, state)
	}
	m.Keys = sortedKeys(seen)
	return m
}

// Tip is the height of the last block.
func (m *Model) Tip() int64 {
	return m.Script.InitialHeight + int64(len(m.Script.Blocks)) - 1
}

// Block returns the block that commits a height.
func (m *Model) Block(height int64) Block {
	return m.Script.Blocks[height-m.Script.InitialHeight]
}

// At returns the committed state of a height. Callers must not change it.
func (m *Model) At(height int64) State {
	return m.states[height-m.Script.InitialHeight]
}

// Before returns a copy of the state a block starts from, upgrades included.
func (m *Model) Before(height int64) State {
	state := State{}
	if height > m.Script.InitialHeight {
		state = m.At(height - 1).clone()
	} else {
		for _, name := range m.Script.InitialStores {
			state[name] = map[string][]byte{}
		}
	}
	state.upgrade(m.Block(height).Upgrades)
	return state
}

// StoreNames lists the state's stores in ascending order.
func (s State) StoreNames() []string {
	names := make([]string, 0, len(s))
	for name := range s {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s State) apply(ops []Op) {
	for _, op := range ops {
		if op.Delete {
			delete(s[op.Store], string(op.Key))
		} else {
			s[op.Store][string(op.Key)] = op.Value
		}
	}
}

func (s State) upgrade(up *types.StoreUpgrades) {
	if up == nil {
		return
	}
	for _, name := range up.Deleted {
		delete(s, name)
	}
	for _, r := range up.Renamed {
		s[r.NewKey] = s[r.OldKey]
		delete(s, r.OldKey)
	}
	for _, name := range up.Added {
		s[name] = map[string][]byte{}
	}
}

func (s State) clone() State {
	out := make(State, len(s))
	for name, records := range s {
		out[name] = make(map[string][]byte, len(records))
		for k, v := range records {
			out[name][k] = v
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) [][]byte {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([][]byte, len(names))
	for i, k := range names {
		out[i] = []byte(k)
	}
	return out
}
