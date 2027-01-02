//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/record"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// A prefix of a MANIFEST can open successfully while omitting the table
// with the switch record. Later commits may still be visible in the WAL.
func TestManifestCuts(t *testing.T) {
	t.Setenv("NIBIRU_BACKFILL_MODE", "disabled")
	for _, tc := range []struct {
		engine      dbm.BackendType
		predecessor bool
	}{{dbm.PebbleDBBackend, false}, {dbm.PebbleDBBackend, true}, {dbm.GoLevelDBBackend, true}} {
		t.Run(fmt.Sprintf("%s-predecessor-%v", tc.engine, tc.predecessor), func(t *testing.T) {
			old := engine
			engine = tc.engine
			defer func() { engine = old }()
			testManifestCuts(t, tc.predecessor)
		})
	}
}

func testManifestCuts(t *testing.T, predecessor bool) {
	n := newNode(t)
	n.blocks(2)
	n.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
	n.blocks(switchAt - 3)
	initial := n.app.LastCommitID()
	if predecessor {
		// An older binary committed U on IAVL, retaining U-1.
		require.EqualValues(t, switchAt, n.app.CommitMultiStore().Commit().Version)
	}
	require.NoError(t, n.db.Close())
	for _, count := range []int{0, 3} {
		t.Run(fmt.Sprintf("blocks-%d", count), func(t *testing.T) {
			r := n.in(t.TempDir())
			r.t = t
			require.NoError(t, os.CopyFS(r.dir, os.DirFS(n.dir)))
			closeStore := r.openReplay(true)
			r.blocks(count)
			want := r.app.LastCommitID()
			image := filepath.Join(t.TempDir(), "flat.db")
			splitManifest(t, r.app.CommitMultiStore().(*historyStore).db.raw, image)
			closeStore()
			require.NoError(t, os.RemoveAll(filepath.Join(r.dir, "flat.db")))
			require.NoError(t, os.Rename(image, filepath.Join(r.dir, "flat.db")))
			current, err := os.ReadFile(filepath.Join(r.dir, "flat.db", "CURRENT"))
			require.NoError(t, err)
			manifest := filepath.Join("flat.db", strings.TrimSpace(string(current)))
			data, err := os.ReadFile(filepath.Join(r.dir, manifest))
			require.NoError(t, err)
			reader := record.NewReader(bytes.NewReader(data), 0)
			missing, inactive := 0, 0
			for offset := int64(0); offset <= int64(len(data)); offset = reader.Offset() {
				t.Run(fmt.Sprintf("cut-%d", offset), func(t *testing.T) {
					c := n.in(t.TempDir())
					c.t = t
					require.NoError(t, os.CopyFS(c.dir, os.DirFS(r.dir)))
					require.NoError(t, os.Truncate(filepath.Join(c.dir, manifest), offset))
					h, err := newChooser(c.dir, log.NewNopLogger()).recorded()
					lost := err == nil && h == 0
					if err == nil && h != 0 {
						db, err := openPebble(flatName, c.dir, &pebble.Options{ReadOnly: true})
						require.NoError(t, err)
						height, err := latestHeight(db)
						require.NoError(t, err)
						active, err := db.Has(multi.ActiveKey())
						require.NoError(t, err)
						require.NoError(t, db.Close())
						if height >= h && !active {
							inactive++
							t.Run("signer", func(t *testing.T) {
								dir := t.TempDir()
								require.NoError(t, os.CopyFS(dir, os.DirFS(c.dir)))
								requireBlockedSigner(t, dir)
							})
							lost = true
						}
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					checked := false
					choose := func(replayErr error) (bool, error) {
						checks := &ConsensusChecks{Source: func(height int64, hash []byte) error {
							require.EqualValues(t, switchAt, height)
							require.Equal(t, initial.Hash, hash)
							return nil
						}}
						return ChooseActivation(ctx, c.dir, "nibiru-localnet-0", false, checks, nil, log.NewNopLogger(), func(first int64, before, stale []byte, _ func() (tmproto.Header, error)) error {
							require.EqualValues(t, switchAt, first)
							if before == nil {
								checked = true
								if replayErr == context.Canceled {
									cancel()
									return nil
								}
								return replayErr
							}
							return nil
						})
					}
					if lost {
						if h == 0 {
							missing++
						}
						t.Logf("readable prefix switch=%d, length %d of %d", h, offset, len(data))
						gap := errors.New("missing replay block")
						_, err = choose(gap)
						require.ErrorIs(t, err, gap)
						_, err = choose(context.Canceled)
						require.ErrorIs(t, err, context.Canceled)
						ctx = t.Context()
						require.NoDirExists(t, filepath.Join(c.dir, damagedName+".db"))
					}
					checked = false
					flat, err := choose(nil)
					require.NoError(t, err)
					require.True(t, flat)
					if offset == int64(len(data)) {
						require.False(t, checked)
						require.NoDirExists(t, filepath.Join(c.dir, damagedName+".db"))
					}
					if lost {
						require.True(t, checked)
						require.DirExists(t, filepath.Join(c.dir, damagedName+".db"))
					}
					closeAgain := c.openReplay(true)
					defer closeAgain()
					c.blocks(int(want.Version - c.app.LastCommitID().Version))
					require.Equal(t, want, c.app.LastCommitID())
				})
				if offset == int64(len(data)) {
					break
				}
				rec, err := reader.Next()
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, rec)
				require.NoError(t, err)
			}
			require.Positive(t, missing)
			if count > 0 {
				require.Positive(t, inactive)
			}
		})
	}
}

// An interrupted fresh join and a cut that lost the restore marker can
// both look empty. Only the latter has a committed consensus height.
func TestLostSnapshotRecord(t *testing.T) {
	dir := t.TempDir()
	require.Zero(t, openMain(t, dir, true))
	readErr := errors.New("read consensus state")
	for _, enabled := range []bool{false, true} {
		for _, failure := range []error{nil, readErr} {
			checks := &ConsensusChecks{Tip: func(int64, []byte) (int64, []byte, error) { return switchAt + 3, nil, failure }}
			flat, err := ChooseActivation(t.Context(), dir, "nibiru-localnet-0", enabled, checks, nil, log.NewNopLogger(), nil)
			require.False(t, flat)
			if failure != nil && enabled {
				require.ErrorIs(t, err, failure)
				require.NotContains(t, err.Error(), joinAgain)
			} else {
				require.ErrorContains(t, err, joinAgain)
				require.NotContains(t, err.Error(), SwitchFlag)
			}
			require.DirExists(t, filepath.Join(dir, "flat.db"))
			require.NoDirExists(t, filepath.Join(dir, damagedName+".db"))
		}
	}
}

// Write the same records in three tables so every run has both cuts.
// Exclude obsolete logs and compactions that can mask a missing table.
func splitManifest(t *testing.T, src *pebble.DB, dir string) {
	t.Helper()
	out, err := pebble.Open(dir, &pebble.Options{DisableWAL: true, DisableAutomaticCompactions: true})
	require.NoError(t, err)
	sw, active := flat.MetaKey("switch/height"), multi.ActiveKey()
	it, err := src.NewIter(nil)
	require.NoError(t, err)
	for it.First(); it.Valid(); it.Next() {
		if !bytes.Equal(it.Key(), sw) && !bytes.Equal(it.Key(), active) {
			require.NoError(t, out.Set(it.Key(), it.Value(), pebble.NoSync))
		}
	}
	require.NoError(t, it.Close())
	require.NoError(t, out.Flush())
	for _, key := range [][]byte{sw, active} {
		v, closer, err := src.Get(key)
		if errors.Is(err, pebble.ErrNotFound) {
			continue
		}
		require.NoError(t, err)
		require.NoError(t, out.Set(key, v, pebble.NoSync))
		require.NoError(t, closer.Close())
		require.NoError(t, out.Flush())
	}
	require.NoError(t, out.Close())
}

func TestPendingImportRestart(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	n.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
	n.blocks(switchAt - 3)
	require.NoError(t, n.db.Close())
	saved := atStep
	defer func() { atStep = saved }()
	scans := 0
	atStep = func(step string) {
		if step == "checking-pending" {
			scans++
		}
	}
	choose := func() {
		t.Helper()
		selected, err := n.chooseReplay(t.Context())
		require.NoError(t, err)
		require.True(t, selected)
	}
	choose()
	require.Zero(t, scans, "fresh import must not scan twice")
	choose()
	require.Equal(t, 1, scans)
	key := flat.LiveKey("bank", []byte("extra"))
	db, err := dbm.NewDB(flatName, dbm.PebbleDBBackend, n.dir)
	require.NoError(t, err)
	require.NoError(t, db.SetSync(key, []byte("unexpected")))
	require.NoError(t, db.Close())
	choose()
	require.Equal(t, 2, scans)
	db, err = dbm.NewDB(flatName, dbm.PebbleDBBackend, n.dir)
	require.NoError(t, err)
	defer db.Close()
	found, err := db.Has(key)
	require.NoError(t, err)
	require.False(t, found)
}

func requireBlockedSigner(t *testing.T, dir string) {
	t.Helper()
	logger := log.NewNopLogger()
	db, err := OpenStore(dir, false, logger)
	require.NoError(t, err)
	defer db.Close()
	pv := new(countedSigner)
	guard := GuardSigner(db, logger)(pv)
	require.ErrorIs(t, guard.SignVote("chain", &tmproto.Vote{}), errComparisonFailed)
	require.ErrorIs(t, guard.SignProposal("chain", &tmproto.Proposal{}), errComparisonFailed)
	require.Zero(t, pv.calls)
	require.Error(t, WaitForLiveCheck(t.Context(), db))
	marked, err := ComparisonMarked(dir)
	require.NoError(t, err)
	require.False(t, marked)
}

func TestReplacementHistoryNotice(t *testing.T) {
	var events bytes.Buffer
	s := newChooser(t.TempDir(), log.NewTMJSONLoggerNoTS(&events))
	require.NoError(t, os.Mkdir(s.path(damagedName), 0700))
	require.NoError(t, s.keepDamaged())
	raw, err := pebble.Open(s.path(flatName), nil)
	require.NoError(t, err)
	defer raw.Close()
	set := func(key []byte, height uint64) {
		require.NoError(t, raw.Set(key, binary.BigEndian.AppendUint64(nil, height), pebble.Sync))
	}
	set(history.LatestKey(), 303)
	check := func(field string, removable bool) {
		t.Helper()
		events.Reset()
		s.logReplacement(raw)
		require.Contains(t, events.String(), field)
		if removable {
			require.Contains(t, events.String(), "may be removed")
		} else {
			require.Contains(t, events.String(), "may hold older heights")
			require.NotContains(t, events.String(), "may be removed")
		}
	}
	check(`"oldest_flat":"unknown"`, false)
	set(backfill.OldestKey(), 137)
	check(`"oldest_flat":137`, false)
	set(backfill.OldestKey(), 1)
	check(`"oldest_flat":1`, true)
	set(flat.MetaKey("prune/cutoff"), 140)
	check(`"oldest_flat":140`, false)
}
