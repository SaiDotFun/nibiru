package iavl

// This file also compiles against upstream github.com/cosmos/iavl v0.20.0.
// scripts/upstream-golden.sh runs it there with IAVL_GOLDEN_OUT set to
// regenerate testdata/upstream.json and the testdata/upstream.db fixture.
// Here it replays the same operations and requires identical results.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	ics23 "github.com/confio/ics23/go"
	"github.com/stretchr/testify/require"
)

const (
	goldenSeeds   = 48
	fixtureSeed   = 7
	goldenJSON    = "testdata/upstream.json"
	fixtureDBName = "upstream"
)

// trace is everything observable from one random operation sequence.
type trace struct {
	Seed     int64            `json:"seed"`
	Digest   string           `json:"digest"`
	Latest   int64            `json:"latest"`
	Retained map[int64]string `json:"retained"`
}

func feed(h hash.Hash, parts ...[]byte) {
	for _, p := range parts {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write(p)
	}
}

func feedInt(h hash.Hash, v int64) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(v))
	h.Write(n[:])
}

// feedTree hashes every record and the root of one saved version.
func feedTree(t *testing.T, h hash.Hash, tree *ImmutableTree) {
	root, err := tree.Hash()
	require.NoError(t, err)
	feed(h, root)
	feedInt(h, tree.Size())
	var keys [][]byte
	_, err = tree.Iterate(func(k, v []byte) bool {
		feed(h, k, v)
		keys = append(keys, k)
		return false
	})
	require.NoError(t, err)
	feedProofs(t, h, tree, root, keys)
}

// feedProofs hashes membership proofs for every eighth key and
// nonmembership proofs next to them and past the last key, since
// eth_getProof serves these bytes for heights kept in IAVL.
func feedProofs(t *testing.T, h hash.Hash, tree *ImmutableTree, root []byte, keys [][]byte) {
	if len(keys) == 0 {
		return
	}
	for i := 0; i < len(keys); i += 8 {
		k := keys[i]
		v, err := tree.Get(k)
		require.NoError(t, err)
		proof, err := tree.GetMembershipProof(k)
		require.NoError(t, err)
		if hasValues(proof.GetExist()) {
			require.True(t, ics23.VerifyMembership(ics23.IavlSpec, root, proof, k, v))
		}
		bz, err := proof.Marshal()
		require.NoError(t, err)
		feed(h, []byte{'p'}, k, bz)
		feedAbsent(t, h, tree, root, append(append([]byte(nil), k...), 0))
	}
	feedAbsent(t, h, tree, root, append(append([]byte(nil), keys[len(keys)-1]...), 0xff))
}

func feedAbsent(t *testing.T, h hash.Hash, tree *ImmutableTree, root, k []byte) {
	if has, err := tree.Has(k); err != nil || has {
		require.NoError(t, err)
		return
	}
	proof, err := tree.GetNonMembershipProof(k)
	require.NoError(t, err)
	if n := proof.GetNonexist(); hasValues(n.Left) && hasValues(n.Right) {
		require.True(t, ics23.VerifyNonMembership(ics23.IavlSpec, root, proof, k))
	}
	bz, err := proof.Marshal()
	require.NoError(t, err)
	feed(h, []byte{'n'}, k, bz)
}

// feedExport hashes the export stream and checks that importing it into
// an empty tree reproduces the root.
func feedExport(t *testing.T, h hash.Hash, tree *ImmutableTree) {
	if tree.Size() == 0 {
		feed(h, []byte("empty export"))
		return
	}
	exp, err := tree.Export()
	require.NoError(t, err)
	defer exp.Close()
	dst, err := NewMutableTree(dbm.NewMemDB(), 0, false)
	require.NoError(t, err)
	imp, err := dst.Import(tree.Version())
	require.NoError(t, err)
	defer imp.Close()
	for {
		node, err := exp.Next()
		if err == ErrorExportDone {
			break
		}
		require.NoError(t, err)
		feed(h, node.Key, node.Value)
		feedInt(h, node.Version)
		feedInt(h, int64(node.Height))
		require.NoError(t, imp.Add(node))
	}
	require.NoError(t, imp.Commit())
	want, err := tree.Hash()
	require.NoError(t, err)
	got, err := dst.Hash()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// runTrace applies seeded sets, removes, saves, prunes, reloads, versioned
// reads and exports to a tree in db.
func runTrace(t *testing.T, seed int64, db dbm.DB) trace {
	rng := rand.New(rand.NewSource(seed))
	h := sha256.New()
	cache := []int{0, 16, 1000}[seed%3]
	keySpace := []int{8, 64, 2048}[seed%3]
	tree, err := NewMutableTree(db, cache, false)
	require.NoError(t, err)
	if seed%4 == 3 {
		tree.SetInitialVersion(uint64(100 + seed))
	}
	key := func() []byte { return []byte(fmt.Sprintf("k%05d", rng.Intn(keySpace))) }
	var saved []int64
	for step := 0; step < 40; step++ {
		for n := rng.Intn(48); n > 0; n-- {
			k := key()
			switch op := rng.Intn(10); {
			case op < 6:
				v := make([]byte, rng.Intn(40))
				rng.Read(v)
				updated, err := tree.Set(k, v)
				require.NoError(t, err)
				feed(h, []byte{'s', bit(updated)}, k, v)
			case op < 9:
				v, removed, err := tree.Remove(k)
				require.NoError(t, err)
				feed(h, []byte{'r', bit(removed)}, k, v)
			default:
				v, err := tree.Get(k)
				require.NoError(t, err)
				feed(h, []byte{'g'}, k, v)
			}
		}
		working, err := tree.WorkingHash()
		require.NoError(t, err)
		root, version, err := tree.SaveVersion()
		require.NoError(t, err)
		require.Equal(t, working, root)
		feed(h, root)
		feedInt(h, version)
		saved = append(saved, version)

		// Read a random retained older version.
		if len(saved) > 1 {
			old := saved[rng.Intn(len(saved)-1)]
			k := key()
			v, err := tree.GetVersioned(k, old)
			require.NoError(t, err)
			feed(h, []byte{'v'}, k, v)
			feedInt(h, old)
		}
		// Prune all but the newest three versions, sometimes.
		if step%7 == 6 && len(saved) > 3 {
			drop := saved[:len(saved)-3]
			require.NoError(t, tree.DeleteVersions(drop...))
			saved = append([]int64(nil), saved[len(saved)-3:]...)
		}
		// Reopen from disk and compare the loaded root.
		if step%10 == 9 {
			tree, err = NewMutableTree(db, cache, false)
			require.NoError(t, err)
			loaded, err := tree.Load()
			require.NoError(t, err)
			require.Equal(t, version, loaded)
			got, err := tree.Hash()
			require.NoError(t, err)
			require.Equal(t, root, got)
		}
		if step%13 == 12 {
			imm, err := tree.GetImmutable(version)
			require.NoError(t, err)
			feedExport(t, h, imm)
		}
	}
	out := trace{Seed: seed, Latest: tree.Version(), Retained: map[int64]string{}}
	versions := tree.AvailableVersions()
	sort.Ints(versions)
	for _, v := range versions {
		imm, err := tree.GetImmutable(int64(v))
		require.NoError(t, err)
		feedTree(t, h, imm)
		root, err := imm.Hash()
		require.NoError(t, err)
		out.Retained[int64(v)] = hex.EncodeToString(root)
	}
	out.Digest = hex.EncodeToString(h.Sum(nil))
	return out
}

// hasValues reports whether ics23 can check p: ics23 v0.9.0 rejects a leaf
// with an empty value, which IAVL stores (upstream behaves the same).
func hasValues(p *ics23.ExistenceProof) bool {
	return p == nil || len(p.Value) > 0
}

func bit(b bool) byte {
	if b {
		return 1
	}
	return 0
}

func TestUpstreamGolden(t *testing.T) {
	dir := os.Getenv("IAVL_GOLDEN_OUT")
	got := make([]trace, goldenSeeds)
	for i := range got {
		seed := int64(i)
		if dir != "" && seed == fixtureSeed {
			db, err := dbm.NewGoLevelDB(fixtureDBName, filepath.Join(dir, "testdata"))
			require.NoError(t, err)
			got[i] = runTrace(t, seed, db)
			require.NoError(t, db.Close())
			continue
		}
		got[i] = runTrace(t, seed, dbm.NewMemDB())
	}
	if dir != "" {
		bz, err := json.MarshalIndent(got, "", " ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, goldenJSON), append(bz, '\n'), 0o644))
		return
	}
	bz, err := os.ReadFile(goldenJSON)
	require.NoError(t, err)
	var want []trace
	require.NoError(t, json.Unmarshal(bz, &want))
	require.Equal(t, want, got)
}

// copyFixture copies the upstream-written database so tests never write to
// the committed files.
func copyFixture(t *testing.T) string {
	src := filepath.Join("testdata", fixtureDBName+".db")
	dst := filepath.Join(t.TempDir(), fixtureDBName+".db")
	require.NoError(t, os.MkdirAll(dst, 0o755))
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, e := range entries {
		bz, err := os.ReadFile(filepath.Join(src, e.Name()))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dst, e.Name()), bz, 0o644))
	}
	return filepath.Dir(dst)
}

func fixtureTrace(t *testing.T) trace {
	bz, err := os.ReadFile(goldenJSON)
	require.NoError(t, err)
	var all []trace
	require.NoError(t, json.Unmarshal(bz, &all))
	return all[fixtureSeed]
}

// TestUpstreamFixture loads a database written by upstream v0.20.0 and
// checks every retained root, the fast index, and one more save.
func TestUpstreamFixture(t *testing.T) {
	if os.Getenv("IAVL_GOLDEN_OUT") != "" {
		t.Skip("writing fixtures")
	}
	want := fixtureTrace(t)
	db, err := dbm.NewGoLevelDB(fixtureDBName, copyFixture(t))
	require.NoError(t, err)
	defer db.Close()
	tree, err := NewMutableTree(db, 0, false)
	require.NoError(t, err)
	latest, err := tree.Load()
	require.NoError(t, err)
	require.Equal(t, want.Latest, latest)
	for v, root := range want.Retained {
		imm, err := tree.GetImmutable(v)
		require.NoError(t, err)
		got, err := imm.Hash()
		require.NoError(t, err)
		require.Equal(t, root, hex.EncodeToString(got), "version %d", v)
	}
	fast, err := tree.IsFastCacheEnabled()
	require.NoError(t, err)
	require.True(t, fast)

	imm, err := tree.GetImmutable(latest)
	require.NoError(t, err)
	it, err := tree.Iterator(nil, nil, true)
	require.NoError(t, err)
	var n int64
	for ; it.Valid(); it.Next() {
		v, err := imm.Get(it.Key())
		require.NoError(t, err)
		require.True(t, bytes.Equal(v, it.Value()))
		n++
	}
	require.NoError(t, it.Close())
	require.Equal(t, imm.Size(), n)

	_, err = tree.Set([]byte("after-upstream"), []byte{1})
	require.NoError(t, err)
	_, v, err := tree.SaveVersion()
	require.NoError(t, err)
	require.Equal(t, latest+1, v)
}
