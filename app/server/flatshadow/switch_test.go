//go:build pebbledb && nibiru_flat_staged

package flatshadow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

func init() {
	// A busy machine must not give a copy up. Tests of the limit lower it.
	commitLimit = time.Minute
	childChoose = func(dir string) (bool, error) { return choose(dir, switchAt) }
	copyBeside = func(n *node, count int) {
		s := n.start()
		n.blocks(1)
		n.waitFor(s)
		n.blocks(count - 1)
		n.stopCaughtUp(s)
	}
}

func choose(dir string, height int64) (bool, error) { return chooseWith(dir, height, false) }

func chooseWith(dir string, height int64, compare bool) (bool, error) {
	return ChooseStore(context.Background(), dir, height, compare, func() (dbm.DB, error) {
		return dbm.NewDB("application", engine, dir)
	}, log.NewNopLogger())
}

// A copy that was imported at the last IAVL block is complete by itself. The
// switch then needs no journal and does not import again.
func TestSwitchWithAnImportOfTheLastBlock(t *testing.T) {
	n := newNode(t)
	n.blocks(switchAt - 2)
	s := n.start()
	n.blocks(1) // the first block that the import can start from
	n.stopCaughtUp(s)
	require.EqualValues(t, switchAt-1, n.importedAt())
	require.NoError(t, n.db.Close())

	stayed := n.in(t.TempDir())
	require.NoError(t, os.CopyFS(stayed.dir, os.DirFS(n.dir)))
	stayed.openDB()
	stayed.app = app.NewNibiruApp(log.NewNopLogger(), stayed.db, nil, true, sims.EmptyAppOptions{})
	stayed.blocks(1)
	want := stayed.state()
	require.NoError(t, stayed.db.Close())

	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("journal lost %v", lost), func(t *testing.T) {
			n := n.in(t.TempDir())
			n.t = t
			require.NoError(t, os.CopyFS(n.dir, os.DirFS(s.dataDir)))
			if lost {
				require.NoError(t, os.RemoveAll(filepath.Join(n.dir, journalDir)))
			}
			var steps []string
			atStep = func(step string) { steps = append(steps, step) }
			defer func() { atStep = func(string) {} }()
			flat, err := choose(n.dir, switchAt)
			require.NoError(t, err)
			require.True(t, flat)
			// "comparing" comes between them if the node stopped before it was done.
			steps = slices.DeleteFunc(steps, func(step string) bool { return step == "comparing" })
			require.Equal(t, []string{"finishing", "verified", "finished"}, steps)
			require.Equal(t, want, n.runFlat())
		})
	}
}

// A kill at any step leaves the node on IAVL or on the flat store. Either way
// the next start finishes the switch, and the first flat block has the state
// that IAVL would have had.
func TestSwitchSurvivesAKillAtEveryStep(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	stops := 0
	require.NoError(t, AttachGate(n.app, switchAt, func() { stops++ }))
	n.blocks(1)
	// Or a slow import can start from the last block and need no journal.
	require.Eventually(t, func() bool { return s.Height() == n.height }, time.Minute, time.Millisecond)
	n.blocks(switchAt - 1 - 3)
	require.Equal(t, 1, stops)
	n.stopCaughtUp(s)
	require.EqualValues(t, 3, n.importedAt())
	last := n.app.LastCommitID()
	for range 2 { // the refusal can be repeated
		_, err := n.app.ABCIServer().FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{
			Height: switchAt, Time: n.time.Add(time.Hour), Hash: make([]byte, 32),
			Header: &tmproto.Header{
				Height: switchAt, Time: n.time.Add(time.Hour), AppHash: last.Hash,
				LastBlockId: tmproto.BlockID{Hash: n.parent},
			},
		})
		// What bft looks for, because it cannot import the type.
		var restart interface{ RestartHeight() int64 }
		require.ErrorAs(t, err, &restart)
		require.EqualValues(t, switchAt, restart.RestartHeight())
	}
	require.Equal(t, last, n.app.LastCommitID())
	require.Equal(t, 1, stops, "the refusal does not ask again")
	require.NoError(t, n.db.Close())

	// What the next block does to a node that stays on IAVL.
	stayed := n.in(t.TempDir())
	require.NoError(t, os.CopyFS(stayed.dir, os.DirFS(n.dir)))
	stayed.openDB()
	stayed.app = app.NewNibiruApp(log.NewNopLogger(), stayed.db, nil, true, sims.EmptyAppOptions{})
	require.Equal(t, last, stayed.app.LastCommitID())
	stayed.blocks(1)
	want := stayed.state()
	require.NoError(t, stayed.db.Close())

	for _, tc := range []struct {
		step    string
		rebuild bool // the journal is lost, so the copy is imported again
		flat    bool // after the kill
	}{
		{step: "finishing"},
		{step: "verified"},
		{step: "finished", flat: true},
		{step: "released", flat: true},
		{step: "discarding", rebuild: true},
		{step: "discarded", rebuild: true},
		{step: "import copy", rebuild: true},
		{step: "import verify", rebuild: true},
		{step: "imported", rebuild: true},
		{step: "adopted", rebuild: true},
		{step: "finished", rebuild: true, flat: true},
	} {
		t.Run(strings.ReplaceAll(fmt.Sprintf("%s rebuild=%v", tc.step, tc.rebuild), " ", "_"), func(t *testing.T) {
			n := n.in(t.TempDir())
			n.t = t
			require.NoError(t, os.CopyFS(n.dir, os.DirFS(s.dataDir)))
			if tc.rebuild {
				require.NoError(t, os.RemoveAll(filepath.Join(n.dir, journalDir)))
			}
			killAt(t, n.dir, tc.step)
			if tc.step == "discarding" {
				require.NoDirExists(t, filepath.Join(n.dir, "flat.db"), "never half deleted")
				require.DirExists(t, filepath.Join(n.dir, "flat-discarded.db"))
			}
			verifying := filepath.Join(n.dir, "flat-verify-checkpoint")
			require.NoError(t, os.MkdirAll(verifying, 0o755))

			// Commands such as rollback ask this before they open application.db.
			owns, err := OwnsStore(n.dir)
			require.NoError(t, err)
			require.Equal(t, tc.flat, owns)

			// Without the setting, the record alone decides.
			flat, err := choose(n.dir, 0)
			require.NoError(t, err)
			require.Equal(t, tc.flat, flat)
			n.openDB()
			iavl := app.NewNibiruApp(log.NewNopLogger(), n.db, nil, true, sims.EmptyAppOptions{})
			require.Equal(t, last, iavl.LastCommitID(), "IAVL is untouched")
			require.NoError(t, n.db.Close())
			if !flat && !tc.rebuild {
				_, err := OpenStore(n.dir, false, log.NewNopLogger())
				require.ErrorContains(t, err, "past its import")
			}

			flat, err = choose(n.dir, switchAt)
			require.NoError(t, err)
			require.True(t, flat)
			require.NoDirExists(t, verifying)
			require.NoDirExists(t, filepath.Join(n.dir, "flat-discarded.db"))
			require.Equal(t, want, n.runFlat())

			// From now on the node is on flat, with or without the setting.
			for _, height := range []int64{0, switchAt} {
				flat, err = choose(n.dir, height)
				require.NoError(t, err)
				require.True(t, flat)
			}
			_, err = choose(n.dir, switchAt+1)
			require.ErrorContains(t, err, "the configuration says")
			require.Error(t, (&Shadow{dataDir: n.dir}).claim(), "the shadow must not take the store")
		})
	}

	t.Run("upgrade", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.CopyFS(dir, os.DirFS(n.dir)))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "upgrade-info.json"),
			fmt.Appendf(nil, `{"name":"v9","height":%d}`, switchAt), 0o600))
		_, err := choose(dir, switchAt)
		require.ErrorContains(t, err, "choose a later height")
	})
	t.Run("ran past the switch", func(t *testing.T) {
		_, err := choose(stayed.dir, switchAt)
		require.ErrorIs(t, err, flatswitch.ErrPassed)
	})
	t.Run("damaged copy", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.CopyFS(dir, os.DirFS(n.dir)))
		manifests, err := filepath.Glob(filepath.Join(dir, "flat.db", "MANIFEST-*"))
		require.NoError(t, err)
		require.NotEmpty(t, manifests)
		for _, file := range manifests {
			require.NoError(t, os.Remove(file))
		}
		_, err = choose(dir, 0)
		require.ErrorContains(t, err, filepath.Join(dir, "flat.db"))
		require.ErrorContains(t, err, "only if it never has")
	})
	t.Run("ran on IAVL after the switch", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.CopyFS(dir, os.DirFS(n.dir)))
		killAt(t, dir, "finished")
		require.NoError(t, os.RemoveAll(filepath.Join(dir, "application.db")))
		require.NoError(t, os.CopyFS(filepath.Join(dir, "application.db"), os.DirFS(filepath.Join(stayed.dir, "application.db"))))
		_, err := choose(dir, 0)
		require.ErrorIs(t, err, flatswitch.ErrPassed)
	})
	t.Run("crash before the mark is removed", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.CopyFS(dir, os.DirFS(n.dir)))
		killAt(t, dir, "finished")
		s := &Shadow{dataDir: dir}
		owned, err := s.owned()
		require.NoError(t, err)
		require.True(t, owned)
		require.ErrorContains(t, s.claim(), "this node's state since height 8")
	})
}
