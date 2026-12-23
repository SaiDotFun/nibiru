package flatshadow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
)

// The copy shares a disk with the node, so it must never be what fills it.
// shortcut: fixed sizes that fit a live state of about 1 GB, measure the need
// from the source once live states are several times larger.
const (
	freeToImport = 10 << 30
	freeToKeep   = 5 << 30
)

var (
	// A block waits this long for the journal, once. Then the copy is given up.
	commitLimit = 500 * time.Millisecond
	// The journal may hold up a hundred blocks for this long in all, so that a
	// disk that is always slow does not slow the node for as long as the copy runs.
	recentLimit = 5 * time.Second
	// A copy that does not stop within this time is left behind.
	stopLimit = 10 * time.Second

	reportEvery = 5 * time.Second
	remindEvery = 10 * time.Minute
)

var (
	errLowDisk = errors.New("not enough free disk space for the flat copy")
	errStopped = errors.New("the flat copy was stopped")
)

// openPebble is set in builds that support Pebble.
var openPebble func(name, dir string, opts *pebble.Options) (dbm.DB, error)

// guard keeps the databases of a failing copy from stopping the node or making
// it wait. Pebble reports a failed write through Logger.Fatalf and expects the
// process to end there, which its default logger does. Only the copy and its
// journal may use a guard. A node's own store has to stop at a failed write.
type guard struct {
	once   sync.Once
	failed chan struct{}
	err    error // read it after failed has closed
}

func newGuard() *guard { return &guard{failed: make(chan struct{})} }

// fail gives the copy up. The first reason stays.
func (g *guard) fail(err error) {
	g.once.Do(func() {
		g.err = err
		close(g.failed)
	})
}

// Err returns why the copy was given up, or nil.
func (g *guard) Err() error {
	select {
	case <-g.failed:
		return g.err
	default:
		return nil
	}
}

// Infof implements pebble.Logger.
func (g *guard) Infof(string, ...any) {}

// Fatalf implements pebble.Logger. It never returns: if it did, Pebble would
// report the lost write as a success. Pebble may hold its locks here, so the
// database is unusable from now on and nobody may wait for it.
func (g *guard) Fatalf(format string, args ...any) {
	g.fail(fmt.Errorf(strings.ReplaceAll(format, ": %v", ": %w"), args...))
	select {}
}

func (g *guard) options() *pebble.Options {
	return &pebble.Options{FS: guardFS{vfs.Default, g}, Logger: g, EventListener: &pebble.EventListener{
		// Pebble retries a failed flush for ever, and later writes wait for it.
		BackgroundError: func(err error) {
			if !errors.Is(err, pebble.ErrCancelledCompaction) {
				g.fail(err)
			}
		},
	}}
}

// check stops the calling goroutine for good if a write failed. Pebble panics on
// some of these errors, also in goroutines of its own where nobody can recover,
// so it must not see them. As with Fatalf, nobody may wait for the database.
func (g *guard) check(err error) error {
	if err != nil && !errors.Is(err, os.ErrClosed) {
		if errors.Is(err, syscall.ENOSPC) {
			// The database never closes, so its deleted files keep their space.
			// Do not truncate them: tables of the import's source are hard links
			// to those of application.db.
			err = fmt.Errorf("%w; restart the node to free the space of the copy", err)
		}
		g.fail(err)
		select {}
	}
	return err
}

// caught gives the copy up after a panic. Use it with defer.
func (g *guard) caught() {
	if p := recover(); p != nil {
		g.fail(fmt.Errorf("panic: %v", p))
	}
}

// guardFS is the file system of the copy's databases. A failed Link is not
// checked, because Pebble copies the file instead.
type guardFS struct {
	vfs.FS
	g *guard
}

func (fs guardFS) file(f vfs.File, err error) (vfs.File, error) {
	if err != nil {
		return nil, err
	}
	return guardFile{f, fs.g}, nil
}

func (fs guardFS) Create(name string) (vfs.File, error) {
	f, err := fs.FS.Create(name)
	return fs.file(f, fs.g.check(err))
}

func (fs guardFS) ReuseForWrite(oldname, newname string) (vfs.File, error) {
	f, err := fs.FS.ReuseForWrite(oldname, newname)
	return fs.file(f, fs.g.check(err))
}

func (fs guardFS) OpenReadWrite(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	return fs.file(fs.FS.OpenReadWrite(name, opts...))
}

func (fs guardFS) OpenDir(name string) (vfs.File, error) { return fs.file(fs.FS.OpenDir(name)) }

func (fs guardFS) Rename(oldname, newname string) error {
	return fs.g.check(fs.FS.Rename(oldname, newname))
}

type guardFile struct {
	vfs.File
	g *guard
}

func (f guardFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	return n, f.g.check(err)
}

func (f guardFile) WriteAt(p []byte, off int64) (int, error) {
	n, err := f.File.WriteAt(p, off)
	return n, f.g.check(err)
}

func (f guardFile) Sync() error     { return f.g.check(f.File.Sync()) }
func (f guardFile) SyncData() error { return f.g.check(f.File.SyncData()) }
func (f guardFile) Close() error    { return f.g.check(f.File.Close()) }

func (f guardFile) SyncTo(length int64) (bool, error) {
	full, err := f.File.SyncTo(length)
	return full, f.g.check(err)
}

// sink hands the node's blocks to the journal, inside the node's commit.
type sink struct {
	*guard
	mu     sync.Mutex // held during append
	append func(journal.Entry) error

	waits  [100]time.Duration // of the last blocks, as a ring
	next   int
	recent time.Duration // sum of waits
}

// Append implements capture.Sink.
func (s *sink) Append(e journal.Entry) error {
	if err := s.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Errorf("panic: %v", p)
			}
		}()
		if err := s.Err(); err != nil {
			done <- err
			return
		}
		done <- s.append(e)
	}()
	begun := time.Now()
	limit := time.NewTimer(commitLimit)
	defer limit.Stop()
	select {
	case err := <-done:
		if err != nil {
			return err
		}
		took := time.Since(begun)
		s.recent += took - s.waits[s.next]
		s.waits[s.next] = took
		s.next = (s.next + 1) % len(s.waits)
		if s.recent <= recentLimit {
			return nil
		}
		s.fail(fmt.Errorf("the journal held up the last %d blocks for %s in all, more than %s",
			len(s.waits), s.recent.Round(time.Millisecond), recentLimit))
	case <-s.failed:
	case <-limit.C:
		s.fail(fmt.Errorf("writing block %d to the journal took more than %s", e.Height(), commitLimit))
	}
	return s.err
}

// Fail implements capture.Sink.
func (s *sink) Fail(err error) { s.fail(err) }

// idle waits until no append is running. After it returns true, none starts
// again if the guard has failed.
func (s *sink) idle(limit time.Duration) bool {
	for end := time.Now().Add(limit); ; time.Sleep(time.Millisecond) {
		if s.mu.TryLock() {
			s.mu.Unlock()
			return true
		} else if time.Now().After(end) {
			return false
		}
	}
}

// outOfSpace reports whether deleting the copy helps the node.
func outOfSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, errLowDisk) || errors.Is(err, journal.ErrFull)
}

// checkFree fails if a disk that the copy writes to has less than need left.
func (s *Shadow) checkFree(need uint64) error {
	for _, dir := range []string{s.dataDir, s.path(flatName)} {
		usage, err := vfs.Default.GetDiskUsage(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if usage.AvailBytes < need {
			return fmt.Errorf("%w: %d MiB is free in %s and it needs %d MiB",
				errLowDisk, usage.AvailBytes>>20, dir, need>>20)
		}
	}
	return nil
}

// free deletes the files of a copy that was given up.
func (s *Shadow) free() error {
	if err := s.discard(); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(s.dataDir, journalDir))
}
