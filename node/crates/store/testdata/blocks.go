// Runs seeded random blocks on the Go flat store and records the app hash of
// every block, for the Rust store to replay. Rust builds the same blocks from
// the same seeds (src/go_blocks_test.rs), so the file holds only results. It
// needs lib/cosmos-sdk/store/flat/multi. From the repo root:
//
//	go run ./node/crates/store/testdata/blocks.go SEED CASES BLOCKS > FILE
//
// A case has several stores with binary names, deletes, rewrites of the same
// value, empty and large values, restarts, and upgrades that add and remove
// stores.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var pool = []string{"\x01", "a", "a\x00", "acc", "bank", "bank2", "evm"}

type result struct {
	Seed   uint64   `json:"seed"`
	First  int64    `json:"first"`
	Hashes []string `json:"hashes"`
	// Records is the SHA-256 of every live, history and changed-key record and
	// of the summaries of the mounted stores after the last block.
	Records string `json:"records"`
}

// rng is SplitMix64, as in src/testutil.rs.
type rng uint64

func (r *rng) below(n int) int {
	*r += 0x9E3779B97F4A7C15
	z := uint64(*r)
	z = (z ^ z>>30) * 0xBF58476D1CE4E5B9
	z = (z ^ z>>27) * 0x94D049BB133111EB
	return int((z ^ z>>31) % uint64(n))
}

func (r *rng) bytes(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(r.below(256))
	}
	return out
}

func (r *rng) key() []byte {
	switch r.below(3) {
	case 0: // the bytes that key escaping treats specially
		out := make([]byte, 1+r.below(3))
		for i := range out {
			out[i] = []byte{0x00, 0x01, 'a', 0xFF}[r.below(4)]
		}
		return out
	case 1:
		return r.bytes(1 + r.below(40))
	default: // few enough to be written again and again
		return []byte{0x10, byte(r.below(64))}
	}
}

func (r *rng) value() []byte {
	switch r.below(8) {
	case 0:
		return []byte{}
	case 1:
		return r.bytes(r.below(3000))
	default:
		return r.bytes(r.below(60))
	}
}

// fixed depends only on the key, so writing it twice is a rewrite.
func fixed(key []byte) []byte {
	if key[0]%3 == 0 {
		return []byte{}
	}
	return append(slices.Clone(key), key...)
}

type node struct {
	db    *pebble.DB
	first int64
	names []string
	store *multi.Store
	keys  map[string]types.StoreKey
}

// open loads the store with names mounted, as a restarted binary does.
func (n *node) open(names []string) {
	upgrades := &types.StoreUpgrades{}
	if n.store != nil {
		check(n.store.Close())
		for _, name := range pool {
			was, is := slices.Contains(n.names, name), slices.Contains(names, name)
			if is && !was {
				upgrades.Added = append(upgrades.Added, name)
			} else if was && !is {
				upgrades.Deleted = append(upgrades.Deleted, name)
			}
		}
	}
	n.names, n.keys = names, map[string]types.StoreKey{}
	n.store = multi.NewStore(n.db, log.NewNopLogger())
	check(n.store.SetInitialVersion(n.first))
	for _, name := range names {
		n.keys[name] = types.NewKVStoreKey(name)
		n.store.MountStoreWithDB(n.keys[name], types.StoreTypeIAVL, nil)
	}
	check(n.store.LoadLatestVersionAndUpgrade(upgrades))
}

func run(seed uint64, blocks int) result {
	r := rng(seed)
	db, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem()})
	check(err)
	n := &node{db: db, first: int64(1 + r.below(500))}
	var names []string
	for _, name := range pool {
		if name == "bank" || r.below(2) == 0 {
			names = append(names, name)
		}
	}
	n.open(names)

	out := result{Seed: seed, First: n.first}
	for i := range blocks {
		if i > 0 {
			switch r.below(12) {
			case 0:
				var next []string
				for _, name := range pool {
					has := slices.Contains(n.names, name)
					if name != "bank" && r.below(3) == 0 {
						has = !has
					}
					if has {
						next = append(next, name)
					}
				}
				n.open(next)
			case 1:
				n.open(n.names)
			}
		}
		for range r.below(60) {
			kv := n.store.GetCommitKVStore(n.keys[n.names[r.below(len(n.names))]])
			key := r.key()
			switch action := r.below(10); {
			case action < 3:
				kv.Delete(key)
			case action < 6:
				kv.Set(key, fixed(key))
			default:
				kv.Set(key, r.value())
			}
		}
		out.Hashes = append(out.Hashes, hex.EncodeToString(n.store.Commit().Hash))
	}
	out.Records = n.records()
	check(n.store.Close())
	check(db.Close())
	return out
}

func (n *node) records() string {
	sum := sha256.New()
	add := func(b []byte) {
		sum.Write(binary.BigEndian.AppendUint32(nil, uint32(len(b))))
		sum.Write(b)
	}
	first := binary.BigEndian.AppendUint64(nil, uint64(n.first))
	it, err := n.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{flat.NSLive}, UpperBound: []byte{flat.NSSummary},
	})
	check(err)
	for it.First(); it.Valid(); it.Next() {
		// Rust keeps no history for the first height, which nothing can read.
		key := it.Key()
		if key[0] == flat.NSHistory && bytes.HasSuffix(key, first) ||
			key[0] == flat.NSChanged && bytes.HasPrefix(key[1:], first) {
			continue
		}
		add(key)
		add(it.Value())
	}
	check(it.Error())
	check(it.Close())
	for _, name := range n.names {
		value, closer, err := n.db.Get(flat.SummaryKey(name))
		if err == pebble.ErrNotFound { // a store that was always empty
			value = make([]byte, 2048)
		} else {
			check(err)
			value = slices.Clone(value)
			check(closer.Close())
		}
		add([]byte(name))
		add(value)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func main() {
	if len(os.Args) != 4 {
		check(fmt.Errorf("usage: blocks.go SEED CASES BLOCKS"))
	}
	var args [3]int
	for i := range args {
		var err error
		args[i], err = strconv.Atoi(os.Args[i+1])
		check(err)
	}
	var out []result
	for i := range args[1] {
		out = append(out, run(uint64(args[0]+i), args[2]))
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	check(enc.Encode(out))
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
