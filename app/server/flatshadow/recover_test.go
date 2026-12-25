//go:build pebbledb

package flatshadow

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A flat store that is damaged after the switch is built again from
// application.db, which still ends at the last IAVL block, and the same blocks
// then give the same state and app hashes.
func TestReplaceADamagedStoreAfterTheSwitch(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(switchAt - 1 - 2)
	n.stopCaughtUp(s)
	require.NoError(t, n.db.Close())
	flat, err := choose(n.dir, switchAt)
	require.NoError(t, err)
	require.True(t, flat)

	type result struct {
		state []string
		hash  []byte
	}
	run := func(n *node) (out []result) {
		for range 3 {
			state := n.runFlat()
			out = append(out, result{state, n.app.LastCommitID().Hash})
		}
		return out
	}
	again := n.in(n.dir) // at U-1, to replay the same blocks
	want := run(n)
	flatDir, damagedDir := filepath.Join(n.dir, "flat.db"), filepath.Join(n.dir, "flat-damaged.db")

	manifests, err := filepath.Glob(filepath.Join(flatDir, "MANIFEST-*"))
	require.NoError(t, err)
	require.NotEmpty(t, manifests)
	for _, path := range manifests {
		require.NoError(t, os.WriteFile(path, []byte("damaged"), 0o600))
	}
	for _, height := range []int64{0, switchAt} {
		_, err = choose(n.dir, height)
		require.ErrorContains(t, err, "rename "+flatDir+" to "+damagedDir)
	}

	// Missing is not damaged: nothing is replaced without the rename.
	require.NoError(t, os.Rename(flatDir, flatDir+".elsewhere"))
	_, err = choose(n.dir, switchAt)
	require.ErrorContains(t, err, "which is missing")
	require.NoDirExists(t, flatDir)
	require.NoError(t, os.Rename(flatDir+".elsewhere", damagedDir))

	// Any other height would run block U on application.db.
	refuse := func() {
		for _, height := range []int64{0, switchAt - 1, switchAt + 1} {
			flat, err := choose(n.dir, height)
			require.ErrorContains(t, err, "--flat-switch-height=8")
			require.False(t, flat)
		}
	}
	refuse()
	for _, step := range []string{"discarded", "imported", "finishing", "finished"} {
		killAt(t, n.dir, step)
		require.DirExists(t, damagedDir)
		if step == "discarded" { // a kill inside Pebble's creation of the database
			require.NoError(t, os.MkdirAll(flatDir, 0o700))
		}
		if step != "finished" {
			refuse()
		}
	}
	// The switch is recorded again, but the old directory is not marked yet.
	require.NoError(t, os.Rename(flatDir, flatDir+".elsewhere"))
	flat, err = choose(n.dir, switchAt)
	require.NoError(t, err)
	require.True(t, flat)
	require.Equal(t, want, run(again))

	flat, err = choose(n.dir, 0)
	require.NoError(t, err)
	require.True(t, flat, "it stays on the flat store")
	kept, err := filepath.Glob(filepath.Join(damagedDir, "MANIFEST-*"))
	require.NoError(t, err)
	require.Equal(t, len(manifests), len(kept), "the node deletes no database by itself")

	// The leftover does not ask for a second replacement, not even when the next
	// damaged store was moved into it.
	require.NoError(t, os.Rename(flatDir, filepath.Join(damagedDir, "flat.db")))
	for _, height := range []int64{0, switchAt} {
		if flat, err = choose(n.dir, height); err == nil && height == 0 {
			_, err = OwnsStore(n.dir) // the start command asks this next
		}
		require.ErrorContains(t, err, "first move "+damagedDir+" away")
		require.False(t, flat)
		require.NoDirExists(t, flatDir)
	}
	require.NoError(t, os.Rename(filepath.Join(damagedDir, "flat.db"), flatDir))
	require.NoError(t, os.Rename(damagedDir, damagedDir+".first"))
	require.NoError(t, os.Rename(flatDir, damagedDir))
	flat, err = choose(n.dir, switchAt)
	require.NoError(t, err)
	require.True(t, flat, "a second replacement")
}

// Pebble makes the directory of a new database first. A kill right after that
// must not stop the node, unless its state should be there.
func TestAnEmptyDirectoryOfTheCopy(t *testing.T) {
	n := newNode(t)
	n.blocks(switchAt - 1)
	require.NoError(t, n.db.Close())
	flatDir := filepath.Join(n.dir, "flat.db")
	require.NoError(t, os.Mkdir(flatDir, 0o700))

	used := filepath.Join(n.dir, usedFile)
	require.NoError(t, os.WriteFile(used, nil, 0o600))
	for _, height := range []int64{0, switchAt} {
		_, err := choose(n.dir, height)
		require.ErrorContains(t, err, "cannot read from "+flatDir)
	}
	left, err := os.ReadDir(flatDir)
	require.NoError(t, err)
	for _, file := range left {
		require.NotContains(t, file.Name(), "MANIFEST", "no database is created on a mount point")
	}
	require.NoError(t, os.Remove(used))

	require.NoError(t, os.WriteFile(filepath.Join(n.dir, ownedFile), nil, 0o600))
	flat, err := choose(n.dir, 0)
	require.NoError(t, err)
	require.False(t, flat)
	n.requireSwitch()
}

func TestWayBackWithoutTheOldDatabase(t *testing.T) {
	dir := t.TempDir()
	require.Contains(t, WayBack(dir), "state sync")
	require.NotContains(t, WayBack(dir), "rename")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "application.db"), 0o700))
	require.Contains(t, WayBack(dir), "if that still has the state", "it cannot be read")
}

func TestWayBackAfterTheOldDatabaseWasDeleted(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(1)
	n.stopCaughtUp(s)
	require.Contains(t, WayBack(n.dir), "rename", "the node has it open")
	require.NoError(t, n.db.Close())
	at := n.height + 1
	n.requireSwitch()
	require.Contains(t, WayBack(n.dir), "ends at height 3")
	require.Contains(t, WayBack(n.dir), "--flat-switch-height=4")

	old := filepath.Join(n.dir, "application.db")
	require.NoError(t, os.RemoveAll(old))
	for _, height := range []int64{0, at} {
		flat, err := choose(n.dir, height)
		require.NoError(t, err)
		require.True(t, flat)
		require.NoDirExists(t, old)
	}
	flat, err := choose(n.dir, at+1)
	require.ErrorContains(t, err, "configuration says")
	require.False(t, flat)
	require.NoDirExists(t, old)
	require.Contains(t, WayBack(n.dir), "state sync")
	require.NotContains(t, WayBack(n.dir), "rename")

	require.NoError(t, os.Rename(filepath.Join(n.dir, "flat.db"), filepath.Join(n.dir, "flat-damaged.db")))
	for _, height := range []int64{0, 1, at} {
		flat, err = choose(n.dir, height)
		require.ErrorContains(t, err, "state sync")
		require.False(t, flat)
		require.NoDirExists(t, old)
	}
	require.NoDirExists(t, filepath.Join(n.dir, "flat.db"))
}

// A node that never switched, or runs on an import, has nothing to replace.
func TestADamagedStoreIsReplacedOnlyAfterTheSwitch(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(1) // the import begins with it
	n.stopCaughtUp(s)
	require.NoError(t, n.db.Close())
	require.NoError(t, os.Mkdir(filepath.Join(n.dir, "flat-damaged.db"), 0o700))
	flat, err := choose(n.dir, 0)
	require.NoError(t, err)
	require.False(t, flat)

	require.NoError(t, own(n.dir)) // the state of a node with --flat-store
	flat, err = choose(n.dir, 0)
	require.NoError(t, err)
	require.False(t, flat)
	_, err = choose(n.dir, n.height+1)
	require.ErrorContains(t, err, "already runs on")
}
