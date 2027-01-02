// Runs seeded random blocks on the Go flat store and records the app hash of
// every block, for the Rust store to replay. Rust builds the same blocks from
// the same seeds (src/go_blocks_test.rs), so the file holds only results. It
// needs lib/cosmos-sdk/store/flat/multi. From the repo root:
//
//	go run ./node/crates/store/testdata/blocks.go SEED CASES BLOCKS [DIR] > FILE
//	go run ./node/crates/store/testdata/blocks.go restore DIR
//
// With DIR it also writes snapshots there, for Rust to restore. Rust answers
// with its own, and restore installs those in a Go store.
//
// A case has several stores with binary names, deletes, rewrites of the same
// value, empty and large values, restarts, upgrades that add and remove stores,
// pruning, and reads and snapshots of old heights.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	protoio "github.com/cosmos/gogoproto/io"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var pool = []string{"\x01", "a", "a\x00", "acc", "bank", "bank2", "evm"}

type result struct {
	Seed   uint64   `json:"seed"`
	First  int64    `json:"first"`
	Hashes []string `json:"hashes"`
	// Reads has one SHA-256 per height read, over everything the reads returned.
	Reads []string `json:"reads"`
	// Streams has the SHA-256 of the uncompressed snapshot of some of them.
	Streams []string `json:"streams"`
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

func run(seed uint64, blocks int, dir string) result {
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
	oldest := n.first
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

		tip := n.first + int64(i)
		if r.below(10) == 0 {
			if keep := int64(r.below(15)); tip-keep >= n.first {
				pruneTo(db, tip, keep)
				oldest = max(oldest, tip-keep)
			}
		}
		if r.below(6) == 0 || i == blocks-1 {
			refused(db, oldest-1, flat.ErrPruned)
			refused(db, tip+1, flat.ErrFutureHeight)
			for k := range 3 {
				height := oldest + int64(r.below(int(tip-oldest+1)))
				out.Reads = append(out.Reads, readAt(db, height, &r))
				if k > 0 {
					continue
				}
				sum := sha256.New()
				check(n.store.Snapshot(uint64(height), protoio.NewDelimitedWriter(sum)))
				out.Streams = append(out.Streams, hex.EncodeToString(sum.Sum(nil)))
				if dir != "" {
					name := fmt.Sprintf("%d-%d-%s.go", seed, height, out.Hashes[height-n.first])
					check(os.WriteFile(filepath.Join(dir, name), n.snapshot(height), 0o600))
				}
			}
		}
	}
	out.Records = n.records()
	check(n.store.Close())
	check(db.Close())
	return out
}

// pruneTo keeps tip and the keep heights below it.
func pruneTo(db *pebble.DB, tip, keep int64) {
	p, err := prune.New(db, pruningtypes.NewCustomPruningOptions(uint64(keep), 10), 0)
	check(err)
	_, err = p.Prune(context.Background(), tip)
	check(err)
	p.Close()
}

func refused(db *pebble.DB, height int64, want error) {
	if _, err := history.NewReader(db, height); !errors.Is(err, want) {
		check(fmt.Errorf("height %d gave %v, want %v", height, err, want))
	}
}

// readAt scans every store of the pool, also those not mounted now, and reads
// single keys.
func readAt(db *pebble.DB, height int64, r *rng) string {
	reader, err := history.NewReader(db, height)
	check(err)
	sum := sha256.New()
	scan := func(store string, start, end []byte, reverse bool) {
		it, err := reader.Iterator(store, start, end, reverse)
		check(err)
		count := uint32(0)
		for ; it.Valid(); it.Next() {
			add(sum, it.Key())
			add(sum, it.Value())
			count++
		}
		check(it.Error())
		check(it.Close())
		add(sum, binary.BigEndian.AppendUint32(nil, count))
	}
	for _, store := range pool {
		scan(store, nil, nil, false)
		scan(store, nil, nil, true)
		a, b := r.key(), r.key()
		scan(store, a, b, false)
		scan(store, a, b, true)
		scan(store, a, nil, true)
		scan(store, nil, b, false)
		for range 4 {
			value, err := reader.Get(store, r.key())
			check(err)
			add(sum, flat.EncodeValue(value))
		}
	}
	check(reader.Close())
	return hex.EncodeToString(sum.Sum(nil))
}

// snapshot is a whole snapshot with an extension after the records.
func (n *node) snapshot(height int64) []byte {
	ch := make(chan io.ReadCloser, 1)
	go func() {
		w := snapshots.NewStreamWriter(ch)
		check(n.store.Snapshot(uint64(height), w))
		if codes := codesAt(height); len(codes) > 0 {
			check(w.WriteMsg(&snapshottypes.SnapshotItem{Item: &snapshottypes.SnapshotItem_Extension{
				Extension: &snapshottypes.SnapshotExtensionMeta{Name: "wasm", Format: 1},
			}}))
			for _, code := range codes {
				check(snapshottypes.WriteExtensionPayload(w, code))
			}
		}
		check(w.Close())
	}()
	out, err := io.ReadAll(snapshots.NewChunkReader(ch))
	check(err)
	return out
}

// codesAt stands for the contract code that goes with a height, from none to
// three pieces.
func codesAt(height int64) (codes [][]byte) {
	for i := range height % 4 {
		codes = append(codes, bytes.Repeat([]byte{byte(i)}, int(7*height)))
	}
	return codes
}

func openStream(file string) *snapshots.StreamReader {
	bz, err := os.ReadFile(file)
	check(err)
	ch := make(chan io.ReadCloser, 1)
	ch <- io.NopCloser(bytes.NewReader(bz))
	close(ch)
	r, err := snapshots.NewStreamReader(ch)
	check(err)
	return r
}

// restore installs a snapshot written by Rust in an empty Go store and commits
// the next block. The file name has the app hashes of both.
func restore(file string) {
	parts := strings.Split(strings.TrimSuffix(filepath.Base(file), ".rust"), "-")
	height, err := strconv.ParseInt(parts[1], 10, 64)
	check(err)
	hash, err := hex.DecodeString(parts[2])
	check(err)

	var names []string
	for r := openStream(file); ; {
		var item snapshottypes.SnapshotItem
		if err := r.ReadMsg(&item); err == io.EOF {
			break
		} else {
			check(err)
		}
		if store := item.GetStore(); store != nil {
			names = append(names, store.Name)
		}
	}
	dir, err := os.MkdirTemp("", "restore")
	check(err)
	defer os.RemoveAll(dir)
	db, err := pebble.Open(filepath.Join(dir, "db"), &pebble.Options{})
	check(err)
	n := &node{db: db}
	n.open(names)

	r := openStream(file)
	next, err := n.store.RestoreVerified(uint64(height), hash, filepath.Join(dir, "staging"), r)
	check(err)
	codes := codesAt(height)
	if (next.GetExtension() != nil) != (len(codes) > 0) {
		check(fmt.Errorf("%s: extension %v, want %d codes", file, next.GetExtension(), len(codes)))
	}
	for i := 0; ; i++ {
		var item snapshottypes.SnapshotItem
		if err := r.ReadMsg(&item); err == io.EOF {
			if i != len(codes) {
				check(fmt.Errorf("%s: %d codes, want %d", file, i, len(codes)))
			}
			break
		} else {
			check(err)
		}
		if i >= len(codes) || !bytes.Equal(item.GetExtensionPayload().GetPayload(), codes[i]) {
			check(fmt.Errorf("%s: code %d differs", file, i))
		}
	}
	check(n.store.FinishRestore())
	if got := n.store.LastCommitID().Hash; !bytes.Equal(got, hash) {
		check(fmt.Errorf("%s: restored to %x", file, got))
	}
	for i, name := range names {
		kv := n.store.GetCommitKVStore(n.keys[name])
		kv.Set([]byte{0x10, byte(i)}, []byte(name))
		kv.Delete([]byte{0x10, byte(i + 1)})
	}
	if got := hex.EncodeToString(n.store.Commit().Hash); got != parts[3] {
		check(fmt.Errorf("%s: next block gives %s", file, got))
	}
	check(n.store.Close())
	check(db.Close())
}

func add(sum hash.Hash, b []byte) {
	sum.Write(binary.BigEndian.AppendUint32(nil, uint32(len(b))))
	sum.Write(b)
}

func (n *node) records() string {
	sum := sha256.New()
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
		add(sum, key)
		add(sum, it.Value())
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
		add(sum, []byte(name))
		add(sum, value)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "restore" {
		files, err := filepath.Glob(filepath.Join(os.Args[2], "*.rust"))
		check(err)
		for _, file := range files {
			restore(file)
		}
		fmt.Println(len(files), "Rust snapshots restored in Go")
		return
	}
	dir := ""
	if len(os.Args) == 5 {
		dir = os.Args[4]
	} else if len(os.Args) != 4 {
		check(errors.New("usage: blocks.go SEED CASES BLOCKS [DIR], or restore DIR"))
	}
	var args [3]int
	for i := range args {
		var err error
		args[i], err = strconv.Atoi(os.Args[i+1])
		check(err)
	}
	var out []result
	for i := range args[1] {
		out = append(out, run(uint64(args[0]+i), args[2], dir))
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
