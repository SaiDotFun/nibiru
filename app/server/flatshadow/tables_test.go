//go:build pebbledb

package flatshadow

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/sstable"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

func TestRestartTableChecks(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []byte
	}{
		{"history", []byte{flat.NSHistory}},
		{"later history block", []byte{flat.NSHistory}},
		{"mixed", []byte{flat.NSHistory, flat.NSChanged}},
		{"changed", []byte{flat.NSChanged}},
		{"summary", []byte{flat.NSSummary}},
		{"metadata", []byte{flat.NSMeta}},
		{"live", []byte{flat.NSLive}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events bytes.Buffer
			s := newChooser(t.TempDir(), log.NewTMJSONLoggerNoTS(&events))
			db, err := openPebble(flatName, s.dataDir, &pebble.Options{})
			require.NoError(t, err)
			for _, ns := range tc.keys {
				require.NoError(t, db.Set([]byte{ns, 1}, []byte("value")))
			}
			later := tc.name == "later history block"
			if later {
				require.NoError(t, db.Set([]byte{flat.NSHistory, 0}, make([]byte, 8192)))
			}
			require.NoError(t, db.(pebbleBacked).DB().Flush())
			require.NoError(t, db.Close())
			require.NoError(t, s.checkTables(t.Context(), false))
			files, err := filepath.Glob(filepath.Join(s.path(flatName), "*.sst"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			data, err := os.ReadFile(files[0])
			require.NoError(t, err)
			var offset uint64
			if later {
				file, err := vfs.Default.Open(files[0])
				require.NoError(t, err)
				readable, err := sstable.NewSimpleReadable(file)
				require.NoError(t, err)
				reader, err := sstable.NewReader(readable, sstable.ReaderOptions{})
				require.NoError(t, err)
				layout, err := reader.Layout()
				require.NoError(t, err)
				require.NoError(t, reader.Close())
				require.Len(t, layout.Data, 2)
				offset = layout.Data[1].Offset
			}
			data[offset] ^= 1
			require.NoError(t, os.WriteFile(files[0], data, 0600))
			damage := s.checkTables(t.Context(), false)
			require.Error(t, damage)
			if tc.name == "live" {
				testBackgroundCorruption(t, damage)
			}
			err = s.checkTables(t.Context(), true)
			if !later {
				require.True(t, pebble.IsCorruptionError(err), "got %v", err)
				return
			}
			require.NoError(t, err)
			db, err = openPebble(flatName, s.dataDir, &pebble.Options{ReadOnly: true})
			require.NoError(t, err)
			defer db.Close()
			old := withFrozen{raw: db.(pebbleBacked).DB(), worker: &historyWorker{dir: s.dataDir}}
			store := historyStore{db: old, logger: s.logger}
			store.checkHistoryTables(t.Context())
			require.Contains(t, events.String(), "flat history table check failed")
		})
	}
}

// Feed an actual checksum error to the listener installed on the active DB.
func testBackgroundCorruption(t *testing.T, damage error) {
	t.Helper()
	require.True(t, pebble.IsCorruptionError(damage))
	dir := t.TempDir()
	logger := log.NewNopLogger()
	original := openPebble
	defer func() { openPebble = original }()
	var report func(error)
	openPebble = func(name, path string, opts *pebble.Options) (dbm.DB, error) {
		report = opts.EventListener.BackgroundError
		return original(name, path, opts)
	}
	db, err := OpenStore(dir, true, logger)
	require.NoError(t, err)
	defer db.Close()
	require.NotNil(t, report)
	pv := new(countedSigner)
	guard := GuardSigner(db, logger)(pv)
	report(errors.New("temporary read failure"))
	require.NoError(t, guard.SignVote("chain", &tmproto.Vote{Height: 5}))
	report(damage)
	report(damage)
	require.ErrorIs(t, guard.SignVote("chain", nil), errComparisonFailed)
	require.ErrorIs(t, guard.SignProposal("chain", nil), errComparisonFailed)
	require.Equal(t, 1, pv.calls)
	failed := ComparisonFailure(db)
	require.Len(t, failed, 1)
	require.True(t, CanRepair(<-failed))
	marked, err := ComparisonMarked(dir)
	require.NoError(t, err)
	require.True(t, marked)
}
