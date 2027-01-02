//go:build pebbledb

package live

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
)

var auditKeys = []string{"a", "a\x00", "b", "d", "e", "f", "g", "h"}

type auditCopy struct {
	*chain
	flat *pebble.DB
	dir  string
}

func auditFixture(t *testing.T, backend dbm.BackendType) *auditCopy {
	db, err := dbm.NewDB("application", backend, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	c := newChain(t, db, true)
	for _, store := range []string{"bank", "wasm"} {
		for _, key := range auditKeys {
			c.store.GetKVStore(c.keys[store]).Set([]byte(key), []byte("value"))
		}
	}
	c.store.Commit()
	dir := t.TempDir()
	dst, err := dbm.NewPebbleDB("flat", dir)
	require.NoError(t, err)
	res, err := Import(t.Context(), db, dst, Options{})
	require.NoError(t, err)
	f := &auditCopy{chain: c, flat: dst.DB(), dir: dir}
	t.Cleanup(func() { require.NoError(t, f.flat.Close()) })
	_, err = multi.Adopt(f.flat, res.Height, res.Timestamp)
	require.NoError(t, err)
	require.NoError(t, prune.HoldComparison(f.flat, 1))
	return f
}

// Cancel on the next read, once both sides have consumed the target leaf.
type stopAfterLeaf struct {
	Source
	target string
	hit    bool
	cancel context.CancelFunc
}

func (s *stopAfterLeaf) Get(key []byte) ([]byte, error) {
	if s.hit {
		s.cancel()
		return nil, context.Canceled
	}
	raw, err := s.Source.Get(key)
	if i := len(key) - 33; err == nil && i > 0 && key[i] == 'n' {
		n, err := iavlnode.Decode(raw, key[i+1:])
		s.hit = err == nil && n.Height == 0 && string(key[:i])+string(n.Key) == s.target
	}
	return raw, err
}

func stopAudit(t *testing.T, f *auditCopy, store, key string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src := &stopAfterLeaf{Source: f.db, target: "s/k:" + store + "/" + key, cancel: cancel}
	_, _, err := ResumeAudit(ctx, src, f.flat, 1, func(_ string, status AuditStatus) {
		if src.hit && status == Resolved {
			cancel()
		}
	}, log.NewNopLogger())
	require.ErrorIs(t, err, context.Canceled)
	_, closer, err := f.flat.Get(prune.AuditCursorKey())
	require.NoError(t, err)
	require.NoError(t, closer.Close())
}

func TestAuditRestartEveryRecord(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			f := auditFixture(t, backend)
			hash, counts, err := Audit(t.Context(), f.db, f.flat, 1)
			require.NoError(t, err)
			for _, store := range []string{"bank", "wasm"} {
				for i, key := range auditKeys {
					stopAudit(t, f, store, key)
					require.NoError(t, f.flat.Close())
					dst, err := dbm.NewPebbleDB("flat", f.dir)
					require.NoError(t, err)
					f.flat = dst.DB()
					p := fixturePosition(t, f)
					require.Equal(t, store, p.Store)
					require.EqualValues(t, i+1, p.Count)
					require.Equal(t, []byte(key+"\x00"), p.Next)
				}
			}
			reads := countReads(f.db)
			got, records, err := ResumeAudit(t.Context(), reads, f.flat, 1, nil, log.NewNopLogger())
			require.NoError(t, err)
			require.Equal(t, hash, got)
			require.Equal(t, counts, records)
			require.Less(t, len(reads.reads), 8)
			t.Logf("final restart read %d tree nodes, counts %v, hash %X", len(reads.reads), records, got)
		})
	}
}

func fixturePosition(t *testing.T, f *auditCopy) *auditPosition {
	t.Helper()
	_, copyHash, err := copiedHashes(f.flat, 1)
	require.NoError(t, err)
	p := loadPosition(f.flat, f.store.LastCommitID(), copyHash, []string{"bank", "bank2", "empty", "wasm"})
	require.NotNil(t, p)
	return p
}

func TestAuditResumeEvidence(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			f := auditFixture(t, backend)
			logger := log.NewNopLogger()
			stopAudit(t, f, "wasm", "b")
			pos := fixturePosition(t, f)
			require.EqualValues(t, 8, pos.Finished["bank"])
			require.Len(t, pos.Finished, 3)
			first := wasmLeaf(t, f, "a")
			// The next lower bound is b\x00. Neither a prefix extension nor
			// another key in the gap before d may escape the comparison.
			for _, key := range []string{"b\x00", "c", "d", "h", "z"} {
				t.Run(key, func(t *testing.T) {
					// Each confirmed difference invalidates the saved position.
					(&auditProgress{db: f.flat, logger: logger, current: &storeAudit{auditPosition: *pos}}).save()
					k := flat.LiveKey("wasm", []byte(key))
					require.NoError(t, f.flat.Set(k, []byte("changed"), pebble.NoSync))
					reads := countReads(f.db)
					_, _, err := ResumeAudit(t.Context(), reads, f.flat, 1, nil, logger)
					var d *Difference
					require.ErrorAs(t, err, &d)
					require.Equal(t, []byte(key), d.Stores[0].Keys[0].Key)
					// The confirmation read the prefix too.
					require.Equal(t, 1, reads.reads[first])
					if key == "d" || key == "h" {
						require.NoError(t, f.flat.Set(k, []byte("value"), pebble.NoSync))
					} else {
						require.NoError(t, f.flat.Delete(k, pebble.NoSync))
					}
				})
			}
			for _, name := range []string{"height", "hash", "format", "damaged", "missing store", "bad summary", "bad count"} {
				t.Run(name, func(t *testing.T) {
					a := &storeAudit{auditPosition: *pos}
					r := auditProgress{db: f.flat, logger: logger, current: a}
					switch name {
					case "height":
						a.Height++
					case "hash":
						a.Hash = []byte("other")
					case "format":
						a.Format++
					case "missing store":
						a.Finished = map[string]int64{"bank": 8}
					case "bad summary":
						a.Summary[0] ^= 1
					case "bad count":
						a.Count++
					}
					r.save()
					if name == "damaged" {
						raw, closer, err := f.flat.Get(prune.AuditCursorKey())
						require.NoError(t, err)
						data := append([]byte(nil), raw...)
						require.NoError(t, closer.Close())
						data[0] ^= 1
						require.NoError(t, f.flat.Set(prune.AuditCursorKey(), data, pebble.NoSync))
					}
					reads := countReads(f.db)
					hash, counts, err := ResumeAudit(t.Context(), reads, f.flat, 1, nil, logger)
					require.NoError(t, err)
					require.Equal(t, f.store.LastCommitID().Hash, hash)
					require.EqualValues(t, 8, counts["wasm"])
					if name == "bad summary" || name == "bad count" {
						require.Len(t, reads.reads, 16) // wasm and the completed bank root
					} else {
						require.Len(t, reads.reads, 30)
					}
				})
			}
		})
	}
}

func TestAuditPeriodicSave(t *testing.T) {
	f := auditFixture(t, dbm.PebbleDBBackend)
	run := &auditProgress{db: f.flat, logger: log.NewNopLogger(), lastSave: time.Now().Add(-11 * time.Second)}
	_, _, err := auditImport(t.Context(), f.db, f.flat, 1, nil, run)
	require.NoError(t, err)
	p := fixturePosition(t, f)
	require.EqualValues(t, 1, p.Count)
	require.Equal(t, []byte("a\x00"), p.Next)
	_, counts, err := ResumeAudit(t.Context(), f.db, f.flat, 1, nil, run.logger)
	require.NoError(t, err)
	require.EqualValues(t, 8, counts["bank"])
}

func wasmLeaf(t *testing.T, f *auditCopy, key string) string {
	t.Helper()
	_, leaves := liveNodes(t, f.db, []string{"wasm"}, 1)
	for leaf := range leaves {
		raw, err := f.db.Get([]byte(leaf))
		require.NoError(t, err)
		n, err := iavlnode.Decode(raw, []byte(leaf[len(leaf)-32:]))
		require.NoError(t, err)
		if string(n.Key) == key {
			return leaf
		}
	}
	t.Fatalf("no leaf for %q", key)
	return ""
}

func TestAuditResumeFallback(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			f := auditFixture(t, backend)
			stopAudit(t, f, "wasm", "d")
			require.NoError(t, f.db.Delete([]byte(wasmLeaf(t, f, "g"))))
			var events []AuditStatus
			hash, counts, err := ResumeAudit(t.Context(), f.db, f.flat, 1, func(store string, status AuditStatus) {
				if store == "wasm" {
					events = append(events, status)
				}
			}, log.NewNopLogger())
			require.NoError(t, err)
			require.Equal(t, []AuditStatus{Suspect, Resolved}, events)
			require.Equal(t, f.store.LastCommitID().Hash, hash)
			require.EqualValues(t, 8, counts["wasm"])
		})
	}
}

func TestAuditSaveFailureContinues(t *testing.T) {
	f := auditFixture(t, dbm.PebbleDBBackend)
	stopAudit(t, f, "bank", "b")
	require.NoError(t, f.flat.Close())
	dst, err := dbm.NewPebbleDBWithOpts("flat", f.dir, &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	f.flat = dst.DB()
	var logs bytes.Buffer
	run := &auditProgress{db: f.flat, logger: log.NewTMJSONLoggerNoTS(&logs)}
	_, counts, err := auditImport(t.Context(), f.db, f.flat, 1, nil, run)
	require.NoError(t, err)
	require.EqualValues(t, 8, counts["bank"])
	require.Contains(t, logs.String(), "cannot save flat comparison progress")
	require.Contains(t, logs.String(), `"continuing":true`)
	require.EqualValues(t, 3, fixturePosition(t, f).Count)
}

func TestAuditConflictingDifferences(t *testing.T) {
	f := auditFixture(t, dbm.PebbleDBBackend)
	stopAudit(t, f, "wasm", "b")
	for _, key := range []string{"a", "d"} {
		require.NoError(t, f.flat.Set(flat.LiveKey("wasm", []byte(key)), []byte("different"), pebble.Sync))
	}
	check := func() error {
		_, _, err := ResumeAudit(t.Context(), f.db, f.flat, 1, nil, log.NewNopLogger())
		return err
	}
	require.ErrorContains(t, check(), "inconsistent reads")
	var d *Difference
	require.ErrorAs(t, check(), &d)
	require.Equal(t, []byte("a"), d.Stores[0].Keys[0].Key)
}

func TestAuditTemporaryReadKeepsPosition(t *testing.T) {
	f := auditFixture(t, dbm.PebbleDBBackend)
	stopAudit(t, f, "wasm", "b")
	before := fixturePosition(t, f)
	temporary := errors.New("temporary read failure")
	src := &hooked{Source: f.db, hook: func(n int64) error {
		if n == 2 {
			return temporary
		}
		return nil
	}}
	_, _, err := ResumeAudit(t.Context(), src, f.flat, 1, nil, log.NewNopLogger())
	require.ErrorIs(t, err, temporary)
	require.Equal(t, before, fixturePosition(t, f))
}

func TestAuditFinishedCounts(t *testing.T) {
	for _, store := range []string{"bank", "empty"} {
		t.Run(store, func(t *testing.T) {
			f := auditFixture(t, dbm.PebbleDBBackend)
			stopAudit(t, f, "wasm", "b")
			a := &storeAudit{auditPosition: *fixturePosition(t, f)}
			a.Finished[store]++
			r := auditProgress{db: f.flat, logger: log.NewNopLogger(), current: a}
			r.save()
			_, counts, err := ResumeAudit(t.Context(), f.db, f.flat, 1, nil, r.logger)
			require.NoError(t, err)
			require.Equal(t, map[string]int64{"bank": 8, "bank2": 0, "empty": 0, "wasm": 8}, counts)
		})
	}
}
