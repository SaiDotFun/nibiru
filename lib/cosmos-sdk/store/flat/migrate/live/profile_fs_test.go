//go:build linux && pebbledb && flatprofile

package live

import (
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble/vfs"
)

const pageSize = 4096

// profFS counts what Pebble asks the file system for. With readOnly it refuses
// every call that would change a file, and takes a shared lock instead of the
// exclusive one that creates LOCK.
type profFS struct {
	vfs.FS
	readOnly bool
	// limits are page cache sizes to simulate, in bytes. Zero means unlimited.
	// Simulation takes a lock per read, so do not time such a run.
	limits []int64
	// disk, if set, delays the misses of the first simulated cache.
	disk *diskModel

	preads, bytes, hintBytes, opens atomic.Int64
	written, syncs                  atomic.Int64
	inFlight, maxInFlight           atomic.Int64
	readNanos                       atomic.Int64

	mu   sync.Mutex
	ids  map[string]uint64
	sims []*pageSim
}

func newProfFS(readOnly bool, limits ...int64) *profFS {
	f := &profFS{FS: vfs.Default, readOnly: readOnly, limits: limits, ids: map[string]uint64{}}
	for _, limit := range limits {
		f.sims = append(f.sims, newPageSim(limit))
	}
	return f
}

type fsCounts struct {
	Preads, Bytes, HintBytes, Opens, Written, Syncs, ReadNanos int64
	// One entry per simulated page cache: reads that would reach a disk, and
	// their bytes in whole pages.
	Misses, MissBytes []int64
}

func (f *profFS) counts() fsCounts {
	c := fsCounts{
		Preads: f.preads.Load(), Bytes: f.bytes.Load(), HintBytes: f.hintBytes.Load(), Opens: f.opens.Load(),
		Written: f.written.Load(), Syncs: f.syncs.Load(), ReadNanos: f.readNanos.Load(),
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sims {
		c.Misses, c.MissBytes = append(c.Misses, s.ios), append(c.MissBytes, s.pages*pageSize)
	}
	return c
}

func (c fsCounts) since(b fsCounts) fsCounts {
	c.Preads -= b.Preads
	c.Bytes -= b.Bytes
	c.HintBytes -= b.HintBytes
	c.Opens -= b.Opens
	c.Written -= b.Written
	c.Syncs -= b.Syncs
	c.ReadNanos -= b.ReadNanos
	for i := range c.Misses {
		c.Misses[i] -= b.Misses[i]
		c.MissBytes[i] -= b.MissBytes[i]
	}
	return c
}

// touch records a read of [off, off+n) in every simulated cache. It returns
// when the modeled disk would have delivered the last of its pages.
func (f *profFS) touch(id uint64, off, n int64) (ready time.Time) {
	if len(f.sims) == 0 || n <= 0 {
		return ready
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, s := range f.sims {
		if at := s.read(id, off/pageSize, (off+n-1)/pageSize, f.disk, i == 0); i == 0 {
			ready = at
		}
	}
	return ready
}

// diskModel is a disk with a fixed latency and limits on reads and bytes per
// second. Any number of requests can wait at once.
type diskModel struct {
	latency   time.Duration
	reads     float64 // per second
	bytes     float64 // per second
	busyUntil time.Time
}

func (d *diskModel) read(pages int) time.Time {
	now := time.Now()
	if d.busyUntil.Before(now) {
		d.busyUntil = now
	}
	cost := max(1/d.reads, float64(pages*pageSize)/d.bytes)
	d.busyUntil = d.busyUntil.Add(time.Duration(cost * float64(time.Second)))
	return d.busyUntil.Add(d.latency)
}

func (f *profFS) wrap(name string, file vfs.File, err error) (vfs.File, error) {
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.ids[name]
	if !ok {
		id = uint64(len(f.ids))
		f.ids[name] = id
	}
	return &profFile{File: file, fs: f, id: id}, nil
}

func (f *profFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	f.opens.Add(1)
	file, err := f.FS.Open(name, opts...)
	return f.wrap(name, file, err)
}

func (f *profFS) denied(op, name string) error {
	if f.readOnly {
		return &os.PathError{Op: op, Path: name, Err: syscall.EROFS}
	}
	return nil
}

func (f *profFS) Create(name string) (vfs.File, error) {
	if err := f.denied("create", name); err != nil {
		return nil, err
	}
	file, err := f.FS.Create(name)
	return f.wrap(name, file, err)
}

func (f *profFS) OpenReadWrite(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	if err := f.denied("open for writing", name); err != nil {
		return nil, err
	}
	file, err := f.FS.OpenReadWrite(name, opts...)
	return f.wrap(name, file, err)
}

func (f *profFS) Link(from, to string) error {
	if err := f.denied("link", to); err != nil {
		return err
	}
	return f.FS.Link(from, to)
}

func (f *profFS) Remove(name string) error {
	if err := f.denied("remove", name); err != nil {
		return err
	}
	return f.FS.Remove(name)
}

func (f *profFS) RemoveAll(name string) error {
	if err := f.denied("remove", name); err != nil {
		return err
	}
	return f.FS.RemoveAll(name)
}

func (f *profFS) Rename(from, to string) error {
	if err := f.denied("rename", from); err != nil {
		return err
	}
	return f.FS.Rename(from, to)
}

func (f *profFS) ReuseForWrite(from, to string) (vfs.File, error) {
	if err := f.denied("reuse", from); err != nil {
		return nil, err
	}
	file, err := f.FS.ReuseForWrite(from, to)
	return f.wrap(to, file, err)
}

func (f *profFS) MkdirAll(dir string, perm os.FileMode) error {
	if err := f.denied("mkdir", dir); err != nil {
		return err
	}
	return f.FS.MkdirAll(dir, perm)
}

// Lock on a read-only source conflicts with a writer's lock, but neither
// creates nor truncates the file, and admits other readers that do the same.
func (f *profFS) Lock(name string) (io.Closer, error) {
	if !f.readOnly {
		return f.FS.Lock(name)
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	lock := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: io.SeekStart}
	if err := syscall.FcntlFlock(file.Fd(), syscall.F_SETLK, &lock); err != nil {
		_ = file.Close()
		return nil, &os.PathError{Op: "lock", Path: filepath.Clean(name), Err: err}
	}
	return file, nil
}

type profFile struct {
	vfs.File
	fs *profFS
	id uint64
}

func (f *profFile) ReadAt(p []byte, off int64) (int, error) {
	now := f.fs.inFlight.Add(1)
	for old := f.fs.maxInFlight.Load(); now > old && !f.fs.maxInFlight.CompareAndSwap(old, now); {
		old = f.fs.maxInFlight.Load()
	}
	begin := time.Now()
	defer func() {
		f.fs.readNanos.Add(int64(time.Since(begin)))
		f.fs.inFlight.Add(-1)
	}()
	n, err := f.File.ReadAt(p, off)
	f.fs.preads.Add(1)
	f.fs.bytes.Add(int64(n))
	if ready := f.fs.touch(f.id, off, int64(n)); f.fs.disk != nil {
		time.Sleep(time.Until(ready))
	}
	return n, err
}

func (f *profFile) Prefetch(off, n int64) error {
	f.fs.hintBytes.Add(n)
	if info, err := f.File.Stat(); err == nil {
		f.fs.touch(f.id, off, min(n, info.Size()-off))
	}
	return f.File.Prefetch(off, n)
}

func (f *profFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	f.fs.written.Add(int64(n))
	return n, err
}

func (f *profFile) Sync() error     { f.fs.syncs.Add(1); return f.File.Sync() }
func (f *profFile) SyncData() error { f.fs.syncs.Add(1); return f.File.SyncData() }

// pageSim is a page cache with clock eviction. It counts one disk read per run
// of missing pages, at most maxIO each, and no kernel read-ahead.
type pageSim struct {
	limit      int // pages, 0 for unlimited
	slots      map[uint64]int
	cached     []simPage
	hand       int
	ios, pages int64
}

type simPage struct {
	key    uint64
	recent bool
	ready  time.Time // when the modeled disk delivers it
}

const maxIO = 256 << 10 / pageSize

func newPageSim(limit int64) *pageSim {
	return &pageSim{limit: int(limit / pageSize), slots: map[uint64]int{}}
}

func (s *pageSim) read(file uint64, first, last int64, disk *diskModel, timed bool) (ready time.Time) {
	var run []uint64
	load := func() {
		if len(run) == 0 {
			return
		}
		s.ios++
		s.pages += int64(len(run))
		var at time.Time
		if timed && disk != nil {
			at = disk.read(len(run))
			ready = at // later than any before it
		}
		for _, key := range run {
			s.insert(simPage{key: key, ready: at})
		}
		run = run[:0]
	}
	for p := first; p <= last; p++ {
		key := file<<36 | uint64(p)
		if slot, ok := s.slots[key]; ok {
			load()
			page := &s.cached[slot]
			page.recent = true
			if page.ready.After(ready) {
				ready = page.ready
			}
			continue
		}
		if run = append(run, key); len(run) == maxIO {
			load()
		}
	}
	load()
	return ready
}

func (s *pageSim) insert(page simPage) {
	if s.limit == 0 || len(s.cached) < s.limit {
		s.slots[page.key] = len(s.cached)
		s.cached = append(s.cached, page)
		return
	}
	for s.cached[s.hand].recent {
		s.cached[s.hand].recent = false
		s.hand = (s.hand + 1) % s.limit
	}
	delete(s.slots, s.cached[s.hand].key)
	s.slots[page.key], s.cached[s.hand] = s.hand, page
	s.hand = (s.hand + 1) % s.limit
}
