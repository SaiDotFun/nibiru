//go:build pebbledb

package flatshadow

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

type stopAtWasm struct {
	live.Source
	cancel context.CancelFunc
}

func (s stopAtWasm) Get(key []byte) ([]byte, error) {
	if bytes.HasPrefix(key, []byte("s/k:wasm/r")) {
		s.cancel()
		return nil, context.Canceled
	}
	return s.Source.Get(key)
}

func TestComparisonRestartChecksLivePrefix(t *testing.T) {
	old := engine
	defer func() { engine = old }()
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			engine = backend
			s, dir := comparisonStore(t, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			require.ErrorIs(t, s.checkImport(ctx, stopAtWasm{s.db.frozen, cancel}), context.Canceled)
			saved, err := s.db.Get(prune.AuditCursorKey())
			require.NoError(t, err)
			require.NotEmpty(t, saved)
			it, err := s.db.Iterator([]byte{flat.NSLive}, flat.LiveKey("wasm", nil))
			require.NoError(t, err)
			require.True(t, it.Valid())
			key := bytes.Clone(it.Key())
			require.NoError(t, it.Close())
			require.NoError(t, s.db.raw.Set(key, []byte("changed"), pebble.Sync))
			require.NoError(t, s.db.Close())
			logger := log.NewNopLogger()
			db, err := OpenStore(dir, false, logger)
			require.NoError(t, err)
			both, err := WithRetainedHistory(db, dir)
			require.NoError(t, err)
			s.db = both.(withFrozen)
			require.Error(t, WaitForLiveCheck(t.Context(), db))
			pv := new(countedSigner)
			require.ErrorIs(t, GuardSigner(db, logger)(pv).SignVote("chain", nil), errComparisonFailed)
			require.Zero(t, pv.calls)
			pending, err := prune.PendingComparison(db.(pebbleBacked).DB())
			require.NoError(t, err)
			require.EqualValues(t, 3, pending)
			commit, err := s.db.frozen.Get([]byte("s/3"))
			require.NoError(t, err)
			require.NotEmpty(t, commit)
		})
	}
}

func TestFullRetryDropsCursor(t *testing.T) {
	s, _ := pendingStore(t)
	key := prune.AuditCursorKey()
	require.NoError(t, s.db.SetSync(key, []byte("saved")))
	require.NoError(t, s.db.worker.startRetry(s.db.raw, time.Now(), retryFullAudit))
	saved, err := s.db.Get(key)
	require.NoError(t, err)
	require.Nil(t, saved)
}

// The first pass resumes near wasm. After a flat read error the independent
// audit must visit bank again, even though its earlier comparison passed.
func TestComparisonFullPassAfterResumedReadError(t *testing.T) {
	old := retryInterval
	retryInterval = time.Millisecond
	defer func() { retryInterval = old }()
	s, _ := comparisonStore(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.ErrorIs(t, s.checkImport(ctx, stopAtWasm{s.db.frozen, cancel}), context.Canceled)
	raw := s.db.raw
	broken := flat.HistoryKey("wasm", []byte{0}, 4)
	require.NoError(t, raw.Set(broken, []byte{0xff}, pebble.Sync))
	require.NoError(t, raw.Set(flat.LiveKey("bank", []byte("extra")), []byte("value"), pebble.Sync))
	probes := 0
	s.logger = onProbeFailure{s.logger, func() {
		probes++
		require.NoError(t, raw.Delete(broken, pebble.Sync))
	}}
	var diff *live.Difference
	require.ErrorAs(t, s.checkImport(t.Context(), s.db.frozen), &diff)
	require.Equal(t, 1, probes)
	require.Equal(t, "bank", diff.Stores[0].Store)
	pending, err := prune.PendingComparison(raw)
	require.NoError(t, err)
	require.EqualValues(t, 3, pending)
}

// Stop the independent pass while it confirms a difference in a store
// that the initial comparison had already completed.
type interruptConfirmation struct {
	live.Source
	cancel      context.CancelFunc
	probingDone bool
	reads       int
}

func (s *interruptConfirmation) Get(key []byte) ([]byte, error) {
	if s.probingDone && bytes.HasPrefix(key, []byte("s/k:bank/r")) {
		s.reads++
		if s.reads == 2 {
			s.cancel()
			return nil, context.Canceled
		}
	}
	return s.Source.Get(key)
}

func TestComparisonRestartAfterInterruption(t *testing.T) {
	for _, mode := range []string{"confirmation", "changed summary"} {
		t.Run(mode, func(t *testing.T) {
			s, dir := comparisonStore(t, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			require.ErrorIs(t, s.checkImport(ctx, stopAtWasm{s.db.frozen, cancel}), context.Canceled)
			raw := s.db.raw
			if mode == "confirmation" {
				old := retryInterval
				retryInterval = time.Millisecond
				defer func() { retryInterval = old }()
				extra := flat.EncodeValue(flat.Value{Present: true, Bytes: []byte("extra")})
				require.NoError(t, raw.Set(flat.HistoryKey("bank", []byte("extra"), 4), extra, pebble.Sync))
				broken := flat.HistoryKey("wasm", []byte{0}, 4)
				require.NoError(t, raw.Set(broken, []byte{0xff}, pebble.Sync))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				src := &interruptConfirmation{Source: s.db.frozen, cancel: cancel}
				s.logger = onProbeFailure{s.logger, func() {
					require.NoError(t, raw.Delete(broken, pebble.Sync))
					src.probingDone = true
				}}
				require.Error(t, s.checkImport(ctx, src))
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.Equal(t, 2, src.reads)
			} else {
				key := history.CommitInfoKey(3)
				data, err := s.db.Get(key)
				require.NoError(t, err)
				var info types.CommitInfo
				require.NoError(t, info.Unmarshal(data))
				for i, store := range info.StoreInfos {
					if store.Name == "bank" {
						info.StoreInfos[i].CommitId.Hash[0] ^= 1
					}
				}
				changed, err := info.Marshal()
				require.NoError(t, err)
				require.NotEqual(t, data, changed)
				require.NoError(t, s.db.SetSync(key, changed))
			}
			require.NoError(t, s.db.Close())
			s.logger = log.NewNopLogger()
			db, err := OpenStore(dir, false, s.logger)
			require.NoError(t, err)
			both, err := WithRetainedHistory(db, dir)
			require.NoError(t, err)
			s.db = both.(withFrozen)
			require.NoError(t, WaitForLiveCheck(t.Context(), db))
			var diff *live.Difference
			err = s.checkImport(t.Context(), s.db.frozen)
			pending, readErr := prune.PendingComparison(s.db.raw)
			require.NoError(t, readErr)
			require.EqualValues(t, 3, pending, "comparison returned %v", err)
			require.ErrorAs(t, err, &diff)
			require.Equal(t, "bank", diff.Stores[0].Store)
		})
	}
}
