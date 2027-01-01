//go:build pebbledb

package flatshadow

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

type countedSigner struct {
	cmttypes.PrivValidator
	calls  int
	during func()
}

func (s *countedSigner) sign() error {
	s.calls++
	if s.during != nil {
		s.during()
	}
	return nil
}

func (s *countedSigner) SignVote(string, *tmproto.Vote) error         { return s.sign() }
func (s *countedSigner) SignProposal(string, *tmproto.Proposal) error { return s.sign() }

func TestComparisonFailsDuringSigning(t *testing.T) {
	w := new(historyWorker)
	w.liveReady.Store(true)
	pv := &countedSigner{during: func() { w.blocked.Store(true) }}
	guard := GuardSigner(withFrozen{worker: w}, log.NewNopLogger())(pv)
	require.ErrorIs(t, guard.SignVote("chain", &tmproto.Vote{Height: 4}), errComparisonFailed)
	w.blocked.Store(false)
	require.ErrorIs(t, guard.SignProposal("chain", &tmproto.Proposal{Height: 4}), errComparisonFailed)
	require.Equal(t, 2, pv.calls)
}

func TestLiveCheckBlocksSigning(t *testing.T) {
	w := new(historyWorker)
	pv := new(countedSigner)
	guard := GuardSigner(withFrozen{worker: w}, log.NewNopLogger())(pv)
	require.ErrorIs(t, guard.SignVote("chain", nil), errLivePending)
	require.ErrorIs(t, guard.SignProposal("chain", nil), errLivePending)
	require.Zero(t, pv.calls)
	w.liveReady.Store(true)
	require.NoError(t, guard.SignVote("chain", &tmproto.Vote{}))
	require.Equal(t, 1, pv.calls)
}

func TestComparisonBlocksSigning(t *testing.T) {
	w := new(historyWorker)
	w.liveReady.Store(true)
	pv := new(countedSigner)
	guard := GuardSigner(withFrozen{worker: w}, log.NewNopLogger())(pv)
	require.NoError(t, guard.SignVote("chain", &tmproto.Vote{Height: 4}))
	require.NoError(t, guard.SignProposal("chain", &tmproto.Proposal{Height: 4}))
	w.blocked.Store(true)
	require.ErrorIs(t, guard.SignVote("chain", nil), errComparisonFailed)
	require.ErrorIs(t, guard.SignProposal("chain", nil), errComparisonFailed)
	require.Equal(t, 2, pv.calls)
}

func TestComparisonFallbackAfterOwnership(t *testing.T) {
	s := Shadow{dataDir: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(s.dataDir, usedFile), nil, 0600))
	cause := errors.New("diagnostic unavailable")
	err := s.keepRefusal(cause)
	require.ErrorIs(t, err, cause)
	require.NotErrorIs(t, err, errNotMarked)
	require.FileExists(t, filepath.Join(s.dataDir, differsFile))
}

type unreadableCommit struct {
	dbm.DB
	once *bool
}

func (db unreadableCommit) Get(key []byte) ([]byte, error) {
	if string(key) == "s/3" && (db.once == nil || !*db.once) {
		if db.once != nil {
			*db.once = true
		}
		return nil, errors.New("temporary read error")
	}
	return db.DB.Get(key)
}

func TestComparisonSigningDeadline(t *testing.T) {
	n := newNode(t)
	n.blocks(3)
	require.NoError(t, n.db.Close())
	n.switchDirect()
	logger := log.NewNopLogger()
	open := func() *historyStore {
		db, err := OpenStore(n.dir, false, logger)
		require.NoError(t, err)
		both, err := WithRetainedHistory(db, n.dir)
		require.NoError(t, err)
		return &historyStore{db: both.(withFrozen), logger: logger}
	}
	s := open()
	w := s.db.worker
	require.NoError(t, prune.HoldComparison(s.db.raw, 3))
	require.NoError(t, w.signingError(time.Now().Add(24*time.Hour)), "no deadline before an error")
	// A transient read is retried in place, even with the comparison still pending.
	var failed bool
	retry := comparisonSource{unreadableCommit{s.db.frozen, &failed}, t.Context(), s}
	value, err := retry.Get([]byte("s/3"))
	require.NoError(t, err)
	require.NotEmpty(t, value)
	require.True(t, failed)
	require.NoError(t, w.signingError(time.Now().Add(6*time.Minute)))
	s.db.frozen = unreadableCommit{DB: s.db.frozen}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.compareImport(ctx)
	}()
	require.Eventually(t, func() bool { return w.retryUntil.Load() != nil }, 5*time.Second, time.Millisecond)
	cancel()
	<-done
	deadline := *w.retryUntil.Load()
	require.NoError(t, w.signingError(deadline.Add(-time.Nanosecond)))
	require.ErrorIs(t, w.signingError(deadline), errComparisonDelayed)
	require.NoError(t, w.startRetry(s.db.raw, deadline, "other"))
	require.Equal(t, deadline, *w.retryUntil.Load())
	require.NoError(t, s.db.Close())

	s = open()
	require.Equal(t, deadline.UnixNano(), s.db.worker.retryUntil.Load().UnixNano())
	// Simulate a restart after five minutes without sleeping in the test.
	first := time.Now().Add(-6 * time.Minute)
	require.NoError(t, new(historyWorker).startRetry(s.db.raw, first, "s/3"))
	require.NoError(t, s.db.Close())
	s = open()
	pv := new(countedSigner)
	guard := GuardSigner(s.db, logger)(pv)
	require.ErrorIs(t, guard.SignVote("chain", nil), errComparisonDelayed)
	require.ErrorIs(t, guard.SignProposal("chain", nil), errComparisonDelayed)
	require.Zero(t, pv.calls)
	source := comparisonSource{s.db.frozen, t.Context(), s}
	_, err = source.Get([]byte("s/latest"))
	require.NoError(t, err)
	require.ErrorIs(t, guard.SignVote("chain", nil), errComparisonDelayed)
	_, err = source.Get([]byte("s/3"))
	require.NoError(t, err)
	require.NoError(t, s.db.worker.signingError(time.Now().Add(6*time.Minute)))
	pending, err := prune.PendingComparison(s.db.raw)
	require.NoError(t, err)
	require.Equal(t, int64(3), pending)
	require.NoError(t, s.db.Close())
	s = open()
	require.Nil(t, s.db.worker.retryUntil.Load())
	guard = GuardSigner(s.db, logger)(pv)
	require.NoError(t, s.checkImport(t.Context(), s.db.frozen))
	require.NoError(t, guard.SignVote("chain", &tmproto.Vote{Height: 4}))
	require.NoError(t, guard.SignProposal("chain", &tmproto.Proposal{Height: 4}))
	require.Equal(t, 2, pv.calls)
	require.NoError(t, s.db.Close())
	s = open()
	require.Nil(t, s.db.worker.retryUntil.Load())
	require.NoError(t, s.db.Close())
}

// Stop at the first read after the audit metadata. A slow comparison must
// not need to reach the last store to clear a transient deadline.
type stopAudit struct {
	dbm.DB
	seen   []string
	stop   error
	cancel context.CancelFunc
}

func (db *stopAudit) Get(key []byte) ([]byte, error) {
	db.seen = append(db.seen, string(key))
	if len(db.seen) > 1 && db.seen[len(db.seen)-2] == "s/3" {
		db.cancel()
		return nil, db.stop
	}
	return db.DB.Get(key)
}

func TestComparisonRetryPlace(t *testing.T) {
	n := newNode(t)
	n.blocks(3)
	require.NoError(t, n.db.Close())
	n.switchDirect()
	logger := log.NewNopLogger()
	open := func() *historyStore {
		db, err := OpenStore(n.dir, false, logger)
		require.NoError(t, err)
		both, err := WithRetainedHistory(db, n.dir)
		require.NoError(t, err)
		return &historyStore{db: both.(withFrozen), logger: logger}
	}
	s := open()
	require.NoError(t, prune.HoldComparison(s.db.raw, 3))
	it, err := dbm.IteratePrefix(s.db.frozen, []byte("s/k:wasm/n"))
	require.NoError(t, err)
	if !it.Valid() {
		require.NoError(t, it.Close())
		it, err = dbm.IteratePrefix(s.db.frozen, []byte("s/k:bank/n"))
		require.NoError(t, err)
	}
	require.True(t, it.Valid())
	late := string(it.Key())
	require.NoError(t, it.Close())
	first := time.Now().Add(-6 * time.Minute)
	require.NoError(t, s.db.worker.startRetry(s.db.raw, first, late))
	require.NoError(t, s.db.Close())
	s = open()
	require.ErrorIs(t, s.db.worker.signingError(time.Now()), errComparisonDelayed)
	src := &stopAudit{DB: s.db.frozen, stop: errors.New("test stop after metadata")}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src.cancel = cancel
	require.ErrorIs(t, s.checkImport(ctx, src), src.stop)
	require.Equal(t, late, src.seen[0])
	require.NoError(t, s.db.worker.signingError(time.Now()))

	// A failed historical iterator also gets a targeted seek before the first store.
	place := string(flat.LiveKey("wasm", []byte("late")))
	require.NoError(t, s.db.worker.startRetry(s.db.raw, first, place))
	src.seen = nil
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	src.cancel = cancel
	require.ErrorIs(t, s.checkImport(ctx, src), src.stop)
	require.NoError(t, s.db.worker.signingError(time.Now()))

	// A flat metadata read fails once. Keep the bytes for the healthy retry.
	key := history.CommitInfoKey(3)
	data, err := s.db.Get(key)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	require.NoError(t, s.db.DeleteSync(key))
	require.ErrorIs(t, s.checkImport(t.Context(), s.db.frozen), flat.ErrPruned)
	require.NoError(t, s.db.worker.startRetry(s.db.raw, first, "\x00"))
	require.NoError(t, s.db.SetSync(key, data))
	src.seen = nil
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	src.cancel = cancel
	require.ErrorIs(t, s.checkImport(ctx, src), src.stop)
	require.NoError(t, s.db.worker.signingError(time.Now().Add(6*time.Minute)))
	pending, err := prune.PendingComparison(s.db.raw)
	require.NoError(t, err)
	require.Equal(t, int64(3), pending)
	require.NoError(t, s.db.Close())
}

func pendingStore(t *testing.T) (*historyStore, string) {
	t.Helper()
	return comparisonStore(t, false)
}

func comparisonStore(t *testing.T, commit bool) (*historyStore, string) {
	t.Helper()
	n := newNode(t)
	n.blocks(3)
	require.NoError(t, n.db.Close())
	n.switchDirect()
	logger := log.NewNopLogger()
	db, err := OpenStore(n.dir, false, logger)
	require.NoError(t, err)
	if commit {
		// Commit U with its activation marker and summaries. Writing
		// only the height would introduce a third fault on restart.
		option, err := StoreOption(db, logger)
		require.NoError(t, err)
		n.app = app.NewNibiruApp(logger, db, nil, true, sims.EmptyAppOptions{}, option)
		closeStore, err := CloseStore(n.app)
		require.NoError(t, err)
		n.blocks(1)
		require.NoError(t, closeStore())
	}
	both, err := WithRetainedHistory(db, n.dir)
	require.NoError(t, err)
	s := &historyStore{db: both.(withFrozen), logger: logger}
	t.Cleanup(func() { require.NoError(t, s.db.Close()) })
	require.NoError(t, prune.HoldComparison(s.db.raw, 3))
	return s, n.dir
}

func TestComparisonInitialSeek(t *testing.T) {
	s, _ := pendingStore(t)
	raw := s.db.raw
	// A broken reverse record precedes the first IAVL key.
	require.NoError(t, raw.Set(history.LatestKey(), binary.BigEndian.AppendUint64(nil, 4), pebble.Sync))
	key := flat.HistoryKey("bank", []byte{0}, 4)
	require.NoError(t, raw.Set(key, []byte{0xff}, pebble.Sync))
	_, _, damage := live.Audit(t.Context(), s.db.frozen, raw, 3)
	require.ErrorIs(t, damage, live.ErrCopyCorrupt)
	var read *live.FlatReadError
	require.ErrorAs(t, damage, &read)
	require.Equal(t, flat.LiveKey("bank", nil), read.Place)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.confirmRead(ctx, 3, damage), context.Canceled)
	require.ErrorIs(t, s.db.worker.signingError(time.Now().Add(6*time.Minute)), errComparisonDelayed)
	require.NoError(t, raw.Delete(key, pebble.Sync))
	require.NoError(t, s.confirmRead(t.Context(), 3, damage))
	require.Nil(t, s.db.worker.retryUntil.Load())
	require.NoError(t, s.checkImport(t.Context(), s.db.frozen))
}

func TestComparisonChecksumRetry(t *testing.T) {
	s, dir := pendingStore(t)
	raw := s.db.raw
	// Isolate one record in its own table. Damage only its data block.
	require.NoError(t, raw.Flush())
	key := flat.LiveKey("bank", []byte{0})
	require.NoError(t, raw.Delete(key, pebble.Sync))
	require.NoError(t, raw.Flush())
	levels, err := raw.SSTables()
	require.NoError(t, err)
	var file string
	for _, level := range levels {
		for _, table := range level {
			if string(table.Smallest.UserKey) == string(key) && string(table.Largest.UserKey) == string(key) {
				file = filepath.Join(dir, "flat.db", table.BackingSSTNum.String()+".sst")
			}
		}
	}
	require.NotEmpty(t, file)
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()
	var b [1]byte
	_, err = f.ReadAt(b[:], 0)
	require.NoError(t, err)
	flip := func() {
		b[0] ^= 1
		_, err := f.WriteAt(b[:], 0)
		require.NoError(t, err)
	}
	flip()
	_, _, damage := live.Audit(t.Context(), s.db.frozen, raw, 3)
	require.ErrorIs(t, damage, live.ErrCopyCorrupt)
	require.ErrorContains(t, damage, "checksum")
	flip()
	require.NoError(t, s.confirmRead(t.Context(), 3, damage))
	require.Nil(t, s.db.worker.retryUntil.Load())
	pending, err := prune.PendingComparison(raw)
	require.NoError(t, err)
	require.Equal(t, int64(3), pending)
	require.NoError(t, s.checkImport(t.Context(), s.db.frozen))
}

func TestComparisonMetadataRetry(t *testing.T) {
	s, _ := pendingStore(t)
	key := history.CommitInfoKey(3)
	data, err := s.db.Get(key)
	require.NoError(t, err)
	require.NoError(t, s.db.SetSync(key, []byte{0xff}))
	_, _, damage := live.Audit(t.Context(), s.db.frozen, s.db.raw, 3)
	require.ErrorIs(t, damage, live.ErrCopyCorrupt)
	require.NoError(t, s.confirmRead(t.Context(), 3, damage))
	require.NotNil(t, s.db.worker.retryUntil.Load())
	require.NoError(t, s.db.SetSync(key, data))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src := &stopAudit{DB: s.db.frozen, cancel: cancel, stop: errors.New("stop after metadata")}
	require.ErrorIs(t, s.checkImport(ctx, src), src.stop)
	require.Nil(t, s.db.worker.retryUntil.Load())
}

func TestComparisonReceiptRetry(t *testing.T) {
	dir := t.TempDir()
	db, err := pebble.Open(dir, &pebble.Options{})
	require.NoError(t, err)
	require.NoError(t, prune.HoldComparison(db, 3))
	require.NoError(t, db.Close())
	db, err = pebble.Open(dir, &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	s := &historyStore{db: withFrozen{raw: db, worker: new(historyWorker)}, logger: log.NewNopLogger()}
	attempts := 0
	hash := []byte("root")
	err = s.publishComparison(t.Context(), time.Millisecond, func() error {
		attempts++
		require.LessOrEqual(t, attempts, 2)
		if attempts == 2 {
			require.NotNil(t, s.db.worker.retryUntil.Load())
			require.Equal(t, retryMetadata, s.db.worker.retryKey)
			require.NoError(t, db.Close())
			db, err = pebble.Open(dir, &pebble.Options{})
			require.NoError(t, err)
			s.db.raw = db
		}
		err := prune.FinishComparison(db, 3, hash, map[string]int64{"bank": 1})
		if attempts == 1 {
			require.ErrorIs(t, err, pebble.ErrReadOnly)
		}
		return err
	})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
	require.Nil(t, s.db.worker.retryUntil.Load())
	passed, err := prune.ComparisonPassed(db, 3, hash)
	require.NoError(t, err)
	require.True(t, passed)
}

// Repair the reverse record only after the audit and its fresh probe failed.
type onProbeFailure struct {
	log.Logger
	repair func()
}

func (l onProbeFailure) Error(msg string, args ...interface{}) {
	if msg == "retrying flat comparison read" || msg == "retrying the frozen IAVL comparison" {
		l.repair()
	}
	l.Logger.Error(msg, args...)
}

type observeRecheck struct {
	dbm.DB
	worker *historyWorker
	walks  int
}

func (o *observeRecheck) Get(key []byte) ([]byte, error) {
	if string(key) == "s/3" {
		o.walks++
		if o.walks == 2 && o.worker.retryUntil.Load() != nil {
			return nil, errors.New("still waiting on a healthy flat read at the second audit")
		}
	}
	return o.DB.Get(key)
}

func TestComparisonThirdRead(t *testing.T) {
	old := retryInterval
	retryInterval = time.Millisecond
	defer func() { retryInterval = old }()
	s, _ := pendingStore(t)
	raw := s.db.raw
	require.NoError(t, raw.Set(history.LatestKey(), binary.BigEndian.AppendUint64(nil, 4), pebble.Sync))
	key := flat.HistoryKey("bank", []byte{0}, 4)
	require.NoError(t, raw.Set(key, []byte{0xff}, pebble.Sync))
	probes := 0
	s.logger = onProbeFailure{s.logger, func() {
		probes++
		require.Equal(t, 1, probes)
		require.Equal(t, string(flat.LiveKey("bank", nil)), s.db.worker.retryKey)
		require.NotNil(t, s.db.worker.retryUntil.Load())
		require.NoError(t, raw.Delete(key, pebble.Sync))
	}}
	src := &observeRecheck{DB: s.db.frozen, worker: s.db.worker}
	require.NoError(t, s.checkImport(t.Context(), src))
	require.Equal(t, 1, probes)
	require.Equal(t, 2, src.walks)
	pending, err := prune.PendingComparison(raw)
	require.NoError(t, err)
	require.Zero(t, pending)
}

func TestComparisonCompletedRetry(t *testing.T) {
	old := retryInterval
	retryInterval = time.Millisecond
	defer func() { retryInterval = old }()
	s, dir := pendingStore(t)
	require.NoError(t, s.checkImport(t.Context(), s.db.frozen))
	key := flat.MetaKey("switch/compare")
	require.NoError(t, s.db.SetSync(key, []byte{0xff}))
	failures := 0
	s.logger = onProbeFailure{s.logger, func() {
		failures++
		require.Equal(t, 1, failures)
		require.NotNil(t, s.db.worker.retryUntil.Load())
		require.NoError(t, s.db.DeleteSync(key))
	}}
	s.compareImport(t.Context())
	require.Equal(t, 1, failures)
	check := func() {
		require.NoError(t, s.db.worker.signingError(time.Now().Add(6*time.Minute)))
		found, err := s.db.Has(prune.ComparisonDeadlineKey())
		require.NoError(t, err)
		require.False(t, found)
		pv := new(countedSigner)
		require.NoError(t, GuardSigner(s.db, s.logger)(pv).SignVote("chain", &tmproto.Vote{Height: 4}))
		require.Equal(t, 1, pv.calls)
	}
	restart := func() {
		require.NoError(t, s.db.Close())
		db, err := OpenStore(dir, false, s.logger)
		require.NoError(t, err)
		both, err := WithRetainedHistory(db, dir)
		require.NoError(t, err)
		s.db = both.(withFrozen)
	}
	check()
	restart()
	check()
	// A legacy receipt retry stored no place. No worker need run at startup.
	require.NoError(t, s.db.worker.startRetry(s.db.raw, time.Now().Add(-6*time.Minute), ""))
	restart()
	check()
}

// mixedReads hides a root, then interrupts a read during confirmation.
type mixedReads struct {
	dbm.DB
	first, second  string
	misses, errors int
}

func (r *mixedReads) Get(key []byte) ([]byte, error) {
	if string(key) == r.first && (r.first != r.second || r.misses == 0) {
		r.misses++
		return nil, nil
	}
	if string(key) == r.second {
		r.errors++
		return nil, errors.New("interrupted read")
	}
	return r.DB.Get(key)
}

func TestComparisonTwoFaults(t *testing.T) {
	root := func(store string) string { return string(binary.BigEndian.AppendUint64([]byte("s/k:"+store+"/r"), 3)) }
	for _, name := range []string{"late flat corruption", "confirmed source damage"} {
		t.Run(name, func(t *testing.T) {
			s, dir := comparisonStore(t, name == "late flat corruption")
			raw := s.db.raw
			source := s.db.frozen
			fault := &mixedReads{DB: source, first: root("bank"), second: root("wasm")}
			want := retryFullAudit
			if name == "late flat corruption" {
				broken := flat.HistoryKey("wasm", []byte{0}, 4)
				require.NoError(t, raw.Set(broken, []byte{0xff}, pebble.Sync))
				_, _, err := live.Audit(t.Context(), source, raw, 3)
				var read *live.FlatReadError
				require.ErrorAs(t, err, &read)
				want = string(read.Place)
				require.Equal(t, "wasm", retryStore(want))
				require.NoError(t, s.db.worker.startRetry(raw, time.Now().Add(-6*time.Minute), want))
				// The expired seek still fails. An earlier store then hits a
				// read error while the confirming audit is starting over.
				fault.second = fault.first
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			s.db.frozen = fault
			s.logger = onProbeFailure{s.logger, cancel}
			s.compareImport(ctx)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.GreaterOrEqual(t, fault.errors, 2)
			if name == "confirmed source damage" {
				require.GreaterOrEqual(t, fault.misses, 2)
			}
			require.Equal(t, want, s.db.worker.retryKey)
			require.ErrorIs(t, s.db.worker.signingError(time.Now()), errComparisonDelayed)
			if want == retryFullAudit {
				// Simulate a restart with the clock two minutes behind.
				key := prune.ComparisonDeadlineKey()
				saved, err := s.db.Get(key)
				require.NoError(t, err)
				binary.BigEndian.PutUint64(saved, uint64(time.Now().Add(2*time.Minute).UnixNano()))
				require.NoError(t, s.db.SetSync(key, saved))
			}
			require.NoError(t, s.db.Close())
			db, err := OpenStore(dir, false, log.NewNopLogger())
			require.NoError(t, err)
			require.NoError(t, WaitForLiveCheck(t.Context(), db))
			both, err := WithRetainedHistory(db, dir)
			require.NoError(t, err)
			s.db = both.(withFrozen)
			s.logger = log.NewNopLogger()
			require.Equal(t, want, s.db.worker.retryKey)
			pv := new(countedSigner)
			guard := GuardSigner(s.db, s.logger)(pv)
			require.ErrorIs(t, guard.SignVote("chain", nil), errComparisonDelayed)
			if name == "late flat corruption" {
				require.NoError(t, s.db.raw.Delete(flat.HistoryKey("wasm", []byte{0}, 4), pebble.Sync))
			}
			s.compareImport(t.Context())
			require.NoError(t, guard.SignVote("chain", &tmproto.Vote{Height: 4}))
			require.Equal(t, 1, pv.calls)
			pending, err := prune.PendingComparison(s.db.raw)
			require.NoError(t, err)
			require.Zero(t, pending)
		})
	}
}
