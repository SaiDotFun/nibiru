package flatshadow

import (
	"bytes"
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
	// A commit waits this long for the journal. Then the node goes on and the
	// block stays queued in memory until the journal has it.
	commitLimit = 100 * time.Millisecond
	// Commits stop waiting while the last hundred of them have waited this long in
	// all, so that a disk that is always slow does not slow the node for as long
	// as the copy runs.
	recentLimit = 5 * time.Second
	// Blocks that wait in memory. At either bound the copy is given up. A disk that
	// also serves the node can stall for seconds, which is a few blocks, or a few
	// hundred while the node catches up. A queue that grows past a thousand does
	// not come from a stall: the journal is slower than the chain. The bytes keep
	// very large blocks from taking the node's memory.
	//
	// With pruning=everything IAVL keeps two heights, so a queue of more than two
	// blocks makes the comparison with IAVL begin again (capture.ErrGap). That
	// costs time and is safe.
	maxQueuedBlocks       = 1000
	maxQueuedBytes  int64 = 64 << 20
	// Time to drain queued writes or abandon a failed database.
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
			// Never truncate checkpoint files. They can share an inode with application.db.
			err = fmt.Errorf("%w; restart the node before cleaning up the copy", err)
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

// sink hands the node's blocks to the journal, in order. The journal is always
// behind the node, because a block is committed before it gets here. After a
// crash with blocks in the queue the journal ends below the node, and the next
// start sees that gap and imports again.
type sink struct {
	*guard
	append func(journal.Entry) error

	mu      sync.Mutex
	queue   []queued      // without the block being written
	pending int           // blocks that the journal does not have yet
	bytes   int64         // of the pending blocks
	height  int64         // of the newest block
	writing bool          // a goroutine runs write
	drained chan struct{} // allocated only when waiting for a writer
	waiting bool          // a commit waits for the newest block

	// Only commits use these, one at a time.
	waits  [100]time.Duration // of the last blocks, as a ring
	next   int
	recent time.Duration // sum of waits
}

type queued struct {
	entry journal.Entry
	size  int64
	done  chan struct{} // closed when the journal has the block
}

// Append implements capture.Sink. It returns nil for a block that is still
// queued. If the journal refuses that block later, the copy is given up then.
func (s *sink) Append(e journal.Entry) error {
	if err := s.Err(); err != nil {
		return err
	}
	e, size, err := copyEntry(e)
	if err != nil {
		return err
	}
	wait := s.recent < recentLimit
	block := queued{e, size, make(chan struct{})}
	if err := s.push(block, wait); err != nil {
		s.fail(err)
		return s.err
	}
	var took time.Duration
	if wait {
		begun := time.Now()
		limit := time.NewTimer(commitLimit)
		defer limit.Stop()
		select {
		case <-block.done:
		case <-s.failed:
			return s.err
		case <-limit.C:
		}
		took = time.Since(begun)
		s.mu.Lock()
		s.waiting = false
		s.mu.Unlock()
	}
	s.recent += took - s.waits[s.next]
	s.waits[s.next] = took
	s.next = (s.next + 1) % len(s.waits)
	return nil
}

func (s *sink) push(block queued, wait bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A single block has no bound, so that the journal's own decides.
	if s.pending > 0 && (s.pending >= maxQueuedBlocks || s.bytes+block.size > maxQueuedBytes) {
		return fmt.Errorf("the journal is too slow: %d blocks with %d MiB wait for it in memory at height %d; "+
			"the limits are %d blocks and %d MiB", s.pending, s.bytes>>20, block.entry.Height(),
			maxQueuedBlocks, maxQueuedBytes>>20)
	}
	s.queue = append(s.queue, block)
	s.pending++
	s.bytes += block.size
	s.height = block.entry.Height()
	s.waiting = wait
	if !s.writing {
		s.writing = true
		go s.write()
	}
	return nil
}

// write empties the queue. It ends when nothing is left or the copy is given up.
func (s *sink) write() {
	for {
		s.mu.Lock()
		if s.Err() != nil {
			s.queue = nil
		}
		if len(s.queue) == 0 {
			s.writing = false
			if s.drained != nil {
				close(s.drained)
				s.drained = nil
			}
			s.mu.Unlock()
			return
		}
		block := s.queue[0]
		s.queue[0] = queued{} // the array lives on
		s.queue = s.queue[1:]
		s.mu.Unlock()

		if err := s.tryAppend(block.entry); err != nil {
			s.fail(err)
			continue
		}
		s.mu.Lock()
		s.pending--
		s.bytes -= block.size
		s.mu.Unlock()
		close(block.done)
	}
}

func (s *sink) tryAppend(e journal.Entry) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return s.append(e)
}

// Fail implements capture.Sink.
func (s *sink) Fail(err error) { s.fail(err) }

// behind returns how many blocks the node has committed without the journal, and
// the height of the newest. A block that a commit still waits for does not count.
// Unlike the journal's methods it never waits for the disk.
func (s *sink) behind() (blocks int, height int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting && s.pending > 0 {
		return s.pending - 1, s.height
	}
	return s.pending, s.height
}

// idle waits until the queue is empty and nothing is being written. After it
// returns true, no write starts again if the guard has failed.
func (s *sink) idle(timeout <-chan time.Time) bool {
	s.mu.Lock()
	if !s.writing {
		s.mu.Unlock()
		return true
	}
	if s.drained == nil {
		s.drained = make(chan struct{})
	}
	drained := s.drained
	s.mu.Unlock()
	select {
	case <-drained:
		return true
	case <-timeout:
		return false
	}
}

// copyEntry returns a copy that shares no memory with the node, which goes on to
// the next block while this one is queued, and about how much memory it takes.
func copyEntry(e journal.Entry) (journal.Entry, int64, error) {
	raw, err := e.Header.Marshal()
	if err != nil {
		return e, 0, err
	}
	out := journal.Entry{BlockHash: bytes.Clone(e.BlockHash), Root: bytes.Clone(e.Root)}
	if err := out.Header.Unmarshal(raw); err != nil {
		return e, 0, err
	}
	size := int64(len(raw))
	for _, store := range e.Stores {
		writes := make([]journal.Write, len(store.Writes))
		for i, w := range store.Writes {
			writes[i].Key = bytes.Clone(w.Key)
			writes[i].New.Present = w.New.Present
			writes[i].New.Bytes = bytes.Clone(w.New.Bytes)
			size += int64(64 + len(w.Key) + len(w.New.Bytes)) // 64 for the Write itself
		}
		out.Stores = append(out.Stores, journal.StoreWrites{Store: store.Store, Writes: writes})
	}
	return out, size, nil
}

// outOfSpace reports whether deleting the copy helps the node.
func outOfSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, errLowDisk) || errors.Is(err, journal.ErrFull)
}

// checkFree fails if a disk that the copy writes to has less than need left.
func (s *Shadow) checkFree(need uint64) error {
	for _, dir := range []string{s.dataDir, s.path(flatName)} {
		if err := checkFreeAt(dir, need); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func checkFreeAt(dir string, need uint64) error {
	usage, err := vfs.Default.GetDiskUsage(dir)
	if err != nil {
		return err
	}
	if usage.AvailBytes < need {
		return fmt.Errorf("%w: %d MiB is free in %s and it needs %d MiB",
			errLowDisk, usage.AvailBytes>>20, dir, need>>20)
	}
	return nil
}

// free deletes the files of a copy that was given up.
func (s *Shadow) free() error {
	if s.closeErr != nil {
		return fmt.Errorf("leaving the copy in place because its databases may still be open: %w", s.closeErr)
	}
	if err := s.discard(); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(s.dataDir, journalDir))
}
