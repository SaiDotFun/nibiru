//go:build pebbledb

package live

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
)

// nodeReads counts how often each IAVL node is read.
type nodeReads struct {
	Source
	mu    sync.Mutex
	reads map[string]int
}

func countReads(src Source) *nodeReads { return &nodeReads{Source: src, reads: map[string]int{}} }

func (s *nodeReads) Get(key []byte) ([]byte, error) {
	// "s/k:<store>/n<hash>"
	if n := len(key) - 33; n > 5 && key[n] == 'n' && key[n-1] == '/' {
		s.mu.Lock()
		s.reads[string(key)]++
		s.mu.Unlock()
	}
	return s.Source.Get(key)
}

// liveNodes returns the keys of the nodes that height commits to. It follows
// the roots itself, apart from the code under test.
func liveNodes(t *testing.T, db dbm.DB, stores []string, height int64) (branches, leaves map[string]bool) {
	t.Helper()
	branches, leaves = map[string]bool{}, map[string]bool{}
	for _, store := range stores {
		prefix := "s/k:" + store + "/"
		root, err := db.Get(binary.BigEndian.AppendUint64([]byte(prefix+"r"), uint64(height)))
		require.NoError(t, err)
		var follow func(hash []byte)
		follow = func(hash []byte) {
			key := prefix + "n" + string(hash)
			raw, err := db.Get([]byte(key))
			require.NoError(t, err)
			n, err := iavlnode.Decode(raw, hash)
			require.NoError(t, err)
			if n.Height == 0 {
				leaves[key] = true
				return
			}
			branches[key] = true
			follow(n.Left)
			follow(n.Right)
		}
		if len(root) > 0 {
			follow(root)
		}
	}
	return branches, leaves
}

// failingIndex ends each scan of the fast index with an error after some
// entries, as a damaged block does.
type failingIndex struct{ Source }

func (s failingIndex) Iterator(start, end []byte) (dbm.Iterator, error) {
	it, err := s.Source.Iterator(start, end)
	return &failingIterator{Iterator: it, left: 7}, err
}

type failingIterator struct {
	dbm.Iterator
	left int
}

func (i *failingIterator) Valid() bool { return i.left > 0 && i.Iterator.Valid() }
func (i *failingIterator) Next()       { i.left--; i.Iterator.Next() }
func (i *failingIterator) Error() error {
	if i.left <= 0 {
		return errors.New("checksum mismatch")
	}
	return i.Iterator.Error()
}

// Whatever the fast index holds, the import reads every live branch exactly
// once and no leaf more than once, and reads no node after the copy phase.
func TestImportWalksOnce(t *testing.T) {
	const height = 10
	fast := []byte("s/k:wasm/f")
	stores := []string{"bank", "bank2", "empty", "wasm"}
	each := func(t *testing.T, db dbm.DB, change func(key, value []byte)) {
		it, err := dbm.IteratePrefix(db, fast)
		require.NoError(t, err)
		var keys, values [][]byte
		for ; it.Valid(); it.Next() {
			keys, values = append(keys, bytes.Clone(it.Key())), append(values, bytes.Clone(it.Value()))
		}
		require.NoError(t, errors.Join(it.Error(), it.Close()))
		require.NotEmpty(t, keys)
		for i := range keys {
			change(keys[i], values[i])
		}
	}
	// Leaves that hang directly from a branch of height 2 are always read, so
	// "few" allows for them.
	const few, all, some = "few", "all", "some"
	for name, tc := range map[string]struct {
		noIndex bool
		tip     int
		damage  func(t *testing.T, db dbm.DB)
		wrap    func(Source) Source
		leaves  string
	}{
		"current index": {leaves: few},
		"no index":      {noIndex: true, leaves: all},
		"older height":  {tip: height + 2, leaves: all},
		"one wrong value": {leaves: few, damage: func(t *testing.T, db dbm.DB) {
			require.NoError(t, db.Set(firstKey(t, db, fast), []byte{2, 1, 9}))
		}},
		"one broken entry": {leaves: few, damage: func(t *testing.T, db dbm.DB) {
			require.NoError(t, db.Set(firstKey(t, db, fast), []byte{2, 9}))
		}},
		"one entry missing": {leaves: few, damage: func(t *testing.T, db dbm.DB) {
			require.NoError(t, db.Delete(firstKey(t, db, fast)))
		}},
		"one entry added": {leaves: few, damage: func(t *testing.T, db dbm.DB) {
			require.NoError(t, db.Set(append(firstKey(t, db, fast), 0), []byte{2, 1, 9}))
		}},
		"every value wrong": {leaves: some, damage: func(t *testing.T, db dbm.DB) {
			each(t, db, func(key, _ []byte) { require.NoError(t, db.Set(key, []byte{2, 1, 9})) })
		}},
		"every entry broken": {leaves: some, damage: func(t *testing.T, db dbm.DB) {
			each(t, db, func(key, _ []byte) { require.NoError(t, db.Set(key, []byte{0xff})) })
		}},
		"every version wrong": {leaves: some, damage: func(t *testing.T, db dbm.DB) {
			each(t, db, func(key, value []byte) {
				_, w := binary.Varint(value)
				require.NoError(t, db.Set(key, append(binary.AppendVarint(nil, 99), value[w:]...)))
			})
		}},
		"index empty": {leaves: some, damage: func(t *testing.T, db dbm.DB) {
			each(t, db, func(key, _ []byte) { require.NoError(t, db.Delete(key)) })
		}},
		"index unreadable partway": {leaves: some, wrap: func(s Source) Source { return failingIndex{s} }},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChain(t, dbm.NewMemDB(), !tc.noIndex)
			c.commitTo(max(height, tc.tip))
			branches, leaves := liveNodes(t, c.db, stores, height)
			if tc.damage != nil {
				tc.damage(t, c.db)
			}
			counts := countReads(c.db)
			var src Source = counts
			if tc.wrap != nil {
				src = tc.wrap(src)
			}
			dst := dbm.NewMemDB()
			afterCopy := -1
			var hints []string
			var completions []<-chan struct{}
			var copying context.Context
			res, err := Import(t.Context(), src, dst, Options{
				Height: height, Workers: 3, shardRecords: testShard,
				Preload: func(ctx context.Context, store string, finished <-chan struct{}) {
					completions = append(completions, finished)
					copying = ctx
					hints = append(hints, store)
				},
				Progress: func(p Progress) {
					if p.Phase == "copy" && p.Done == p.Total {
						afterCopy = len(counts.reads) // no worker is left
					}
				},
			})
			require.NoError(t, err)
			require.Equal(t, []string{"bank", "bank2", "wasm"}, hints)
			require.ErrorIs(t, copying.Err(), context.Canceled)
			for _, finished := range completions {
				select {
				case <-finished:
				default:
					t.Fatal("store still has readers after copy")
				}
			}
			require.Len(t, counts.reads, afterCopy, "read a node after the copy phase")
			requireImported(t, c, dst, height)
			require.Zero(t, recopied(res))

			leafReads := 0
			for key, n := range counts.reads {
				require.Equal(t, 1, n)
				if leaves[key] {
					leafReads++
				} else {
					require.True(t, branches[key], "read a node that the root does not reach")
				}
			}
			for key := range branches {
				require.Equal(t, 1, counts.reads[key], "skipped a branch")
			}
			t.Logf("%d branches, %d of %d leaves read", len(branches), leafReads, len(leaves))
			switch tc.leaves {
			case few:
				require.Less(t, leafReads, len(leaves)/2)
			case all:
				require.Equal(t, len(leaves), leafReads)
			case some:
				require.Greater(t, leafReads, len(leaves)/3)
			}
		})
	}
}

// markers returns the import's progress markers.
func markers(t *testing.T, dst dbm.DB) (keys, values [][]byte) {
	t.Helper()
	all, raw := dump(t, dst)
	for i, key := range all {
		if bytes.HasPrefix(key, flat.MetaKey(metaShard)) {
			keys, values = append(keys, key), append(values, raw[i])
		}
	}
	return keys, values
}

// A resumed import walks only the subtrees that no marker proves. The copied
// state of older binaries proves nothing, because they copied first.
func TestResumeWalksWhatIsLeft(t *testing.T) {
	const height, stateAt = 10, 32 // a marker starts with the subtree's hash
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(height)
	stores := []string{"bank", "bank2", "wasm"}
	// Cutting the trees reads the nodes down to the subtree roots.
	cut := countReads(c.db)
	info, err := c.store.GetCommitInfo(height)
	require.NoError(t, err)
	for _, s := range info.StoreInfos {
		tr, err := openTree(cut, s.Name, height, s.CommitId.Hash)
		require.NoError(t, err)
		_, _, err = tr.shards(testShard)
		require.NoError(t, err)
	}
	branches, _ := liveNodes(t, c.db, stores, height)
	require.Less(t, len(cut.reads), len(branches)/2)

	opts := Options{Workers: 2, shardRecords: testShard}
	for name, tc := range map[string]struct {
		state   byte
		damage  bool // change flat records that the marker covers
		walks   bool
		smaller bool
	}{
		"smaller sections after copy":         {state: stateCopied, smaller: true},
		"smaller sections after verification": {state: stateVerified, smaller: true},
		"proven, not read back":               {state: stateCopied},
		"proven, damaged before restart":      {state: stateCopied, damage: true, walks: true},
		"read back":                           {state: stateVerified},
		"verified by an older binary":         {state: stateOldVerified},
		"copied by an older binary":           {state: stateOldCopied, damage: true, walks: true},
	} {
		t.Run(name, func(t *testing.T) {
			dst := dbm.NewMemDB()
			_, err := Import(t.Context(), c.db, &failingSync{DB: dst}, opts) // all but the last write
			require.Error(t, err)
			keys, values := markers(t, dst)
			require.Greater(t, len(keys), 3)
			for i, key := range keys {
				require.EqualValues(t, stateVerified, values[i][stateAt])
				values[i][stateAt] = tc.state
				require.NoError(t, dst.Set(key, values[i]))
			}
			if tc.damage {
				live := flat.LiveKey("wasm", nil)
				require.NoError(t, dst.Set(firstKey(t, dst, live), []byte("wrong")))
				require.NoError(t, dst.Set(append(bytes.Clone(live), bytes.Repeat([]byte{0xff}, 9)...), []byte("extra")))
			}
			src := countReads(c.db)
			resume := opts
			if tc.smaller {
				resume.shardRecords /= 4 // preserve the proven parent even after resizing
			}
			res, err := Import(t.Context(), src, dst, resume)
			require.NoError(t, err)
			requireImported(t, c, dst, height)
			if tc.walks {
				require.Greater(t, len(src.reads), len(cut.reads))
			} else {
				require.Equal(t, cut.reads, src.reads)
			}
			// Only a failed readback needs a subtree a second time.
			if tc.state == stateOldCopied {
				require.Zero(t, recopied(res))
				for _, n := range src.reads {
					require.Equal(t, 1, n)
				}
			} else if tc.damage {
				require.EqualValues(t, 2, recopied(res))
			}

			src = countReads(c.db)
			again, err := Import(t.Context(), src, dst, opts)
			require.NoError(t, err)
			require.Equal(t, res, again)
			require.Empty(t, src.reads, "a completed import reads no nodes")
		})
	}

	t.Run("unknown state", func(t *testing.T) {
		dst := dbm.NewMemDB()
		_, err := Import(t.Context(), c.db, &failingSync{DB: dst}, opts)
		require.Error(t, err)
		keys, values := markers(t, dst)
		values[0][stateAt] = 9
		require.NoError(t, dst.Set(keys[0], values[0]))
		_, err = Import(t.Context(), c.db, dst, opts)
		require.ErrorIs(t, err, flat.ErrCorrupt)
	})
}

// A damaged node stops the import before it publishes anything, wherever the
// node is, unless the fast index proves the leaf that it holds.
func TestImportChecksEveryBranch(t *testing.T) {
	const height = 4
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(height)
	branches, _ := liveNodes(t, c.db, []string{"bank", "wasm"}, height)
	for key := range branches {
		flipLast(t, c.db, []byte(key))
		dst := dbm.NewMemDB()
		_, err := Import(t.Context(), c.db, dst, Options{Workers: 1, shardRecords: testShard})
		require.ErrorIs(t, err, flat.ErrCorrupt)
		done, err := Completed(dst)
		require.NoError(t, err)
		require.Nil(t, done)
		flipLast(t, c.db, []byte(key))
	}
}

// A value that changes in memory after its hash was checked reaches both the
// record and the summary, so the copy agrees with itself. The checks before U
// accept it. The comparison after U names the key, and the source still has the
// right value.
func TestOnlyCompareFindsAConsistentError(t *testing.T) {
	const height = 6
	c := newChain(t, dbm.NewMemDB(), true)
	c.commitTo(height)
	copied, err := dbm.NewPebbleDBWithOpts("flat", t.TempDir(), &pebble.Options{})
	require.NoError(t, err)
	defer copied.Close()
	res, err := Import(t.Context(), c.db, copied, Options{shardRecords: testShard})
	require.NoError(t, err)

	keys := make([]string, 0, len(c.states[height]["wasm"]))
	for key := range c.states[height]["wasm"] {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	bad := keys[len(keys)/2]
	var sum lthash.Summary
	for _, key := range keys {
		value := []byte(c.states[height]["wasm"][key])
		if key == bad {
			value = append(value, 1)
			require.NoError(t, copied.Set(flat.LiveKey("wasm", []byte(key)), value))
		}
		sum.Add("wasm", []byte(key), value)
	}
	require.NoError(t, copied.Set(flat.SummaryKey("wasm"), sum[:]))

	require.NoError(t, VerifySource(c.db, copied))
	_, err = multi.Adopt(copied.DB(), res.Height, res.Timestamp)
	require.NoError(t, err)
	_, err = verify.Check(t.Context(), copied.DB(), 2)
	require.NoError(t, err)

	_, err = Compare(t.Context(), c.db, copied.DB(), height, CompareOptions{Workers: 2, shardRecords: testShard})
	var diff *Difference
	require.ErrorAs(t, err, &diff)
	require.Len(t, diff.Stores, 1)
	require.Equal(t, "wasm", diff.Stores[0].Store)
	require.Len(t, diff.Stores[0].Keys, 1)
	require.Equal(t, []byte(bad), diff.Stores[0].Keys[0].Key)
	require.Equal(t, c.states[height]["wasm"][bad], string(diff.Stores[0].Keys[0].Source.Bytes))
}
