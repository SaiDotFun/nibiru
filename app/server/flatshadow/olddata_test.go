//go:build pebbledb

package flatshadow

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	cmtstore "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/store"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

// checkOldAppDB runs the command on the node in home/data.
func checkOldAppDB(t *testing.T, home string, settings map[string]any) (string, error) {
	t.Helper()
	ctx := sdkserver.NewDefaultContext()
	ctx.Viper.Set(flags.FlagHome, home)
	ctx.Config.SetRoot(home)
	for key, value := range settings {
		ctx.Viper.Set(key, value)
	}
	var out bytes.Buffer
	cmd := OldDataCommand()
	cmd.SetArgs(nil)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(context.WithValue(t.Context(), sdkserver.ServerContextKey, ctx))
	return out.String(), err
}

// setBlocks writes a block store that holds the blocks from base to height.
func setBlocks(t *testing.T, dir string, base, height int64) {
	t.Helper()
	db, err := dbm.NewDB("blockstore", dbm.PebbleDBBackend, dir)
	require.NoError(t, err)
	store.SaveBlockStoreState(&cmtstore.BlockStoreState{Base: base, Height: height}, db)
	require.NoError(t, db.Close())
}

func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		out[path] = string(raw)
		return err
	}))
	return out
}

// A full application switches, runs on, and starts again without the old
// database once the command says that it is free to remove.
func TestCheckOldAppDB(t *testing.T) {
	everything := map[string]any{sdkserver.FlagPruning: "everything"}
	nothing := map[string]any{sdkserver.FlagPruning: "nothing"}
	home := t.TempDir()
	n := newNode(t)
	n.blocks(3)
	s := n.start()
	require.NoError(t, AttachGate(n.app, switchAt, func() {}))
	n.blocks(1)
	// The copy then starts at height 4, below all that "everything" keeps.
	require.Eventually(t, func() bool { return s.Height() == n.height }, time.Minute, 10*time.Millisecond)
	n.blocks(switchAt - 1 - 4)
	n.stopCaughtUp(s)
	require.NoError(t, n.db.Close())
	require.NoError(t, os.CopyFS(filepath.Join(home, "data"), os.DirFS(n.dir)))
	n = n.in(filepath.Join(home, "data"))
	old := filepath.Join(n.dir, "application.db")

	_, err := checkOldAppDB(t, home, everything)
	require.ErrorContains(t, err, "does not run on the flat store")
	flat, err := choose(n.dir, switchAt)
	require.NoError(t, err)
	require.True(t, flat)

	n.runFlat() // tip 8: "everything" keeps 6 to 8
	_, err = checkOldAppDB(t, home, everything)
	require.ErrorContains(t, err, "block store", "without it nobody knows about a rebuild")
	setBlocks(t, n.dir, switchAt, 8)
	before := files(t, n.dir)
	out, err := checkOldAppDB(t, home, everything)
	require.NoError(t, err)
	require.Contains(t, out, "PROOFS ONLY")
	require.Contains(t, out, "heights 6 to 7")
	require.Contains(t, out, "until height 10")
	require.Contains(t, out, "replay of 1 blocks")
	out, err = checkOldAppDB(t, home, nothing)
	require.NoError(t, err)
	require.Contains(t, out, "NEEDED: only application.db has heights 1 to ")
	require.Contains(t, out, "always need it")
	_, err = checkOldAppDB(t, home, map[string]any{sdkserver.FlagPruning: "custom"})
	require.ErrorContains(t, err, "pruning")
	require.Equal(t, before, files(t, n.dir), "the command only reads")

	n.runFlat()
	n.runFlat()
	out, err = checkOldAppDB(t, home, everything)
	require.NoError(t, err)
	require.Contains(t, out, "NOT NEEDED FOR QUERIES")
	require.Contains(t, out, "replay of 3 blocks")
	require.NotContains(t, out, "FREE TO REMOVE", "block 8 is still there")
	require.Contains(t, out, "this answer will not change")
	out, err = checkOldAppDB(t, home, map[string]any{
		sdkserver.FlagPruning: "everything", sdkserver.FlagMinRetainBlocks: 100,
	})
	require.NoError(t, err)
	require.Contains(t, out, "NOT NEEDED FOR QUERIES")
	require.NotContains(t, out, "this answer will not change")
	setBlocks(t, n.dir, switchAt+1, 10)
	out, err = checkOldAppDB(t, home, everything)
	require.NoError(t, err)
	require.Contains(t, out, "FREE TO REMOVE")
	require.Contains(t, out, "LOSES heights 1 to ", "an export can still read them")
	require.NotContains(t, out, "REBUILD")
	out, err = checkOldAppDB(t, home, nothing)
	require.NoError(t, err)
	require.Contains(t, out, "block 8 is pruned")
	require.DirExists(t, old)

	require.NoError(t, os.RemoveAll(old))
	out, err = checkOldAppDB(t, home, everything)
	require.NoError(t, err)
	require.Contains(t, out, "nothing to remove")
	for _, height := range []int64{0, switchAt} {
		flat, err = choose(n.dir, height)
		require.NoError(t, err)
		require.True(t, flat, "the record in flat.db decides, not the old database")
		n.runFlat()
	}
	out, err = checkOldAppDB(t, home, everything)
	require.NoError(t, err)
	require.Contains(t, out, "nothing to remove", "a start leaves an empty database")
}

// While a damaged flat store is being replaced, the old database is its source.
func TestCheckOldAppDBDuringARebuild(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "data")
	damaged := filepath.Join(dir, "flat-damaged.db")
	check := func() (string, error) {
		return checkOldAppDB(t, home, map[string]any{sdkserver.FlagPruning: "everything"})
	}
	require.NoError(t, os.MkdirAll(damaged, 0o755))
	_, err := check()
	require.ErrorContains(t, err, "does not run on the flat store", "never used: nothing to replace")

	require.NoError(t, os.WriteFile(filepath.Join(dir, usedFile), nil, 0o600))
	out, err := check()
	require.NoError(t, err)
	require.Contains(t, out, "NEEDED", "no new store yet")

	db, err := dbm.NewDB(flatName, dbm.PebbleDBBackend, dir)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, ownedFile), nil, 0o600))
	before := files(t, dir)
	out, err = check()
	require.NoError(t, err)
	require.Contains(t, out, "NEEDED", "a new store without the switch record")
	require.Equal(t, before, files(t, dir), "the command only reads")

	require.NoError(t, os.WriteFile(filepath.Join(damaged, "replaced"), nil, 0o600))
	out, err = check()
	require.NoError(t, err)
	require.NotContains(t, out, "NEEDED", "an earlier replacement is finished")
}

func TestOpenToReadBothEngines(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.GoLevelDBBackend, dbm.PebbleDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			dir := t.TempDir()
			db, err := dbm.NewDB("application", backend, dir)
			require.NoError(t, err)
			require.NoError(t, db.SetSync([]byte("key"), []byte("value")))
			require.NoError(t, db.Close())
			before := files(t, dir)

			db, err = openToRead("application", dir)
			require.NoError(t, err)
			value, err := db.Get([]byte("key"))
			require.NoError(t, err)
			require.Equal(t, "value", string(value))
			require.NoError(t, db.Close())
			require.Equal(t, before, files(t, dir), "the command only reads")
		})
	}
	_, err := openToRead("application", t.TempDir())
	require.ErrorContains(t, err, "Keep application.db")
}
