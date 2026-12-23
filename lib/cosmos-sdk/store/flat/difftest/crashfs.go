package difftest

import (
	"math/rand"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble/vfs"
)

// CrashFS is an in-memory file system that loses power at a chosen sync. From
// that sync on, nothing more becomes durable, although the running process
// sees no error. Restart then discards what was not durable.
type CrashFS struct {
	vfs.FS // the strict MemFS
	mem    *vfs.MemFS

	mu      sync.Mutex
	syncs   int
	crashAt int
	onCrash func()
	crashed bool
	logs    map[string][]byte // full write-ahead logs at the crash
}

// NewCrashFS returns a file system with no crash scheduled. It holds only the
// durable, empty directories dirs: Pebble does not sync the parent of a database
// directory it creates, and a node's data directory is older than any crash.
func NewCrashFS(dirs ...string) (*CrashFS, error) {
	mem := vfs.NewStrictMem()
	for _, dir := range dirs {
		if err := mem.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		for path := dir; ; path = mem.PathDir(path) {
			f, err := mem.OpenDir(path)
			if err != nil {
				return nil, err
			}
			if err := f.Sync(); err != nil {
				return nil, err
			}
			if err := f.Close(); err != nil {
				return nil, err
			}
			if path == mem.PathDir(path) {
				break
			}
		}
	}
	return &CrashFS{FS: mem, mem: mem}, nil
}

// CrashAt schedules a crash at the n-th sync from now, starting at 1. That
// sync does not take effect. onCrash runs just before it, on the goroutine that
// syncs.
func (fs *CrashFS) CrashAt(n int, onCrash func()) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.syncs, fs.crashAt, fs.onCrash = 0, n, onCrash
}

// Syncs counts the syncs since NewCrashFS, CrashAt or Restart.
func (fs *CrashFS) Syncs() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.syncs
}

// Restart returns the disk to its durable state and reports whether the
// scheduled crash happened. The database must be closed. With a non-nil rng,
// each write-ahead log also keeps a random part of its unsynced tail, as a
// real disk may.
func (fs *CrashFS) Restart(rng *rand.Rand) (crashed bool, err error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.crashed {
		fs.mem.ResetToSyncedState()
		fs.mem.SetIgnoreSyncs(false)
		if rng != nil {
			err = fs.tearLogs(rng)
		}
	}
	crashed = fs.crashed
	fs.syncs, fs.crashAt, fs.onCrash, fs.crashed, fs.logs = 0, 0, nil, false, nil
	return crashed, err
}

func (fs *CrashFS) beforeSync() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.syncs++
	if fs.syncs != fs.crashAt {
		return
	}
	// Run onCrash first: a commit that returns after the freeze is not durable.
	if fs.onCrash != nil {
		fs.onCrash()
	}
	fs.crashed = true
	fs.mem.SetIgnoreSyncs(true)
	fs.logs = map[string][]byte{}
	fs.walkLogs("/", func(path string) error {
		data, err := fs.read(path)
		fs.logs[path] = data
		return err
	})
}

func (fs *CrashFS) tearLogs(rng *rand.Rand) error {
	return fs.walkLogs("/", func(path string) error {
		synced, err := fs.read(path)
		if err != nil {
			return err
		}
		full := fs.logs[path]
		if len(full) <= len(synced) {
			return nil
		}
		// The two agree up to the last sync, so this keeps a prefix of what
		// was written after it.
		cut := len(synced) + rng.Intn(len(full)-len(synced)+1)
		file, err := fs.mem.Create(path)
		if err != nil {
			return err
		}
		if _, err := file.Write(append([]byte{}, full[:cut]...)); err != nil {
			return err
		}
		if err := file.Sync(); err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
		dir, err := fs.mem.OpenDir(fs.mem.PathDir(path))
		if err != nil {
			return err
		}
		if err := dir.Sync(); err != nil {
			return err
		}
		return dir.Close()
	})
}

func (fs *CrashFS) walkLogs(dir string, visit func(path string) error) error {
	names, err := fs.mem.List(dir)
	if err != nil {
		return err
	}
	for _, name := range names {
		path := fs.mem.PathJoin(dir, name)
		info, err := fs.mem.Stat(path)
		if err != nil {
			continue // removed by a background job since List
		}
		if info.IsDir() {
			err = fs.walkLogs(path, visit)
		} else if strings.HasSuffix(name, ".log") {
			err = visit(path)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (fs *CrashFS) read(path string) ([]byte, error) {
	info, err := fs.mem.Stat(path)
	if err != nil {
		return nil, err
	}
	file, err := fs.mem.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data := make([]byte, info.Size())
	if len(data) > 0 {
		_, err = file.ReadAt(data, 0)
	}
	return data, err
}

func (fs *CrashFS) wrap(file vfs.File, err error) (vfs.File, error) {
	if err != nil {
		return nil, err
	}
	return &crashFile{File: file, fs: fs}, nil
}

// Create implements vfs.FS.
func (fs *CrashFS) Create(name string) (vfs.File, error) { return fs.wrap(fs.mem.Create(name)) }

// Open implements vfs.FS.
func (fs *CrashFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	return fs.wrap(fs.mem.Open(name, opts...))
}

// OpenReadWrite implements vfs.FS.
func (fs *CrashFS) OpenReadWrite(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	return fs.wrap(fs.mem.OpenReadWrite(name, opts...))
}

// OpenDir implements vfs.FS.
func (fs *CrashFS) OpenDir(name string) (vfs.File, error) { return fs.wrap(fs.mem.OpenDir(name)) }

// ReuseForWrite implements vfs.FS.
func (fs *CrashFS) ReuseForWrite(oldname, newname string) (vfs.File, error) {
	return fs.wrap(fs.mem.ReuseForWrite(oldname, newname))
}

type crashFile struct {
	vfs.File
	fs *CrashFS
}

func (f *crashFile) Sync() error {
	f.fs.beforeSync()
	return f.File.Sync()
}

func (f *crashFile) SyncData() error {
	f.fs.beforeSync()
	return f.File.SyncData()
}
