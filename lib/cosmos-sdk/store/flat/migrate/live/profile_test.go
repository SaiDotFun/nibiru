//go:build linux && pebbledb && flatprofile

// Component profile of the direct import at U. It answers which read path lets
// a validator finish every check in the pause. Run one path per process:
//
//	PROFILE_SOURCE=dir PROFILE_PATH=base go test -run TestProfile
//
// The source is opened read-only. The copy goes to a new directory in TMPDIR.
package live

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/sstable"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// pathConfig is one read path for the import's walk. The zero value is what the
// node does.
type pathConfig struct {
	Workers   int   // 0 for the default, half the CPUs
	CacheMiB  int64 // source block cache, 0 for Pebble's 8 MiB
	OpenFiles int   // source table limit, 0 for Pebble's 1000
	Ahead     int   // reads outstanding ahead of the walk
	KeyOrder  bool  // read branches in key order first

	shardRecords int64
	want         func(store string, live int64) (bool, error) // for KeyOrder
}

// paths names one change each, then combinations of them.
var paths = map[string]pathConfig{
	"base":      {},
	"workers4":  {Workers: 4},
	"workers16": {Workers: 16},
	"workers64": {Workers: 64},
	"ahead64":   {Ahead: 64},
	"cache256":  {CacheMiB: 256},
	"cache1024": {CacheMiB: 1024},
	"files":     {OpenFiles: 20000},
	"keyorder":  {KeyOrder: true},
	"tree64":    {Workers: 64, OpenFiles: 20000},
	"keyorder3": {KeyOrder: true, Workers: 3, OpenFiles: 20000},
}

type phase struct {
	Name           string
	Seconds        float64
	CPUSeconds     float64
	PeakRSSMiB     int64 // highest of the process during the phase
	DiskReadBytes  int64 // what the kernel fetched for this process
	DiskWriteBytes int64
	InFlight       float64 // mean source reads outstanding
	Source, Copy   fsCounts
}

type meter struct {
	src, dst *profFS
	at       time.Time
	cpu      time.Duration
	io       [2]int64
	s, d     fsCounts
	phases   []phase
}

func cpuTime() time.Duration {
	var u syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &u)
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// procField reads one number from a file of "name: value" lines.
func procField(file, name string) int64 {
	raw, _ := os.ReadFile(file)
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) > 1 && strings.TrimSuffix(f[0], ":") == name {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			return n
		}
	}
	return -1
}

func (m *meter) mark() {
	_ = os.WriteFile("/proc/self/clear_refs", []byte("5"), 0) // restart VmHWM
	m.s, m.d = m.src.counts(), m.dst.counts()
	m.io = [2]int64{procField("/proc/self/io", "read_bytes"), procField("/proc/self/io", "write_bytes")}
	m.cpu, m.at = cpuTime(), time.Now()
}

func (m *meter) done(name string) {
	wall := time.Since(m.at)
	p := phase{
		Name: name, Seconds: wall.Seconds(), CPUSeconds: (cpuTime() - m.cpu).Seconds(),
		PeakRSSMiB:     procField("/proc/self/status", "VmHWM") >> 10,
		DiskReadBytes:  procField("/proc/self/io", "read_bytes") - m.io[0],
		DiskWriteBytes: procField("/proc/self/io", "write_bytes") - m.io[1],
		Source:         m.src.counts().since(m.s), Copy: m.dst.counts().since(m.d),
	}
	p.InFlight = float64(p.Source.ReadNanos) / float64(wall)
	m.phases = append(m.phases, p)
	m.mark()
}

type outcome struct {
	Height, Records int64
	PauseSeconds    float64 // everything before the background comparison
	Root            string
	Phases          []phase
	Scan            []scanCounts `json:",omitempty"`
	MaxInFlight     int64
}

func openWith(name, dir string, fs vfs.FS, c pathConfig, readOnly bool) (*dbm.PebbleDB, func(), error) {
	opts := &pebble.Options{FS: fs, ReadOnly: readOnly, ErrorIfNotExists: readOnly, MaxOpenFiles: c.OpenFiles}
	release := func() {}
	if readOnly && c.CacheMiB > 0 {
		cache := pebble.NewCache(c.CacheMiB << 20)
		opts.Cache, release = cache, cache.Unref
	}
	db, err := dbm.NewPebbleDBWithOpts(name, dir, opts)
	return db, release, err
}

// runPath imports the source's latest height into a new copy and runs the checks
// that stay in the pause: source commit, table checksums and a scan of the flat
// records. Then it runs the comparison with IAVL, which does not.
func runPath(ctx context.Context, c pathConfig, source string, src *profFS, dest string) (out *outcome, err error) {
	m := &meter{src: src, dst: newProfFS(false)}
	m.mark()
	db, release, err := openWith("application", source, src, c, true)
	if err != nil {
		return nil, err
	}
	defer release()
	defer func() { err = errors.Join(err, db.Close()) }()
	dst, _, err := openWith("flat", dest, m.dst, pathConfig{}, false)
	if err != nil {
		return nil, err
	}
	closed := false
	defer func() {
		if !closed {
			err = errors.Join(err, dst.Close())
		}
	}()
	m.done("open")

	out = &outcome{}
	var walk Source = db
	if c.KeyOrder {
		info, err := latestCommit(db)
		if err != nil {
			return nil, err
		}
		if c.want == nil {
			c.want = cheaperInOrder(db.DB())
		}
		table, counts, err := newBranchTable(ctx, db, info, c.want)
		if err != nil {
			return nil, err
		}
		walk, out.Scan = table, counts
		m.done("keyorder")
	}
	if c.Ahead > 0 {
		ahead := newAheadSource(walk, c.Ahead, c.shardRecords)
		defer ahead.wait()
		walk = ahead
	}

	opts := Options{Workers: c.Workers, shardRecords: c.shardRecords, Progress: func(p Progress) {
		if p.Phase == "copy" && p.Done == p.Total {
			m.done("copy")
		}
	}}
	res, err := Import(ctx, walk, dst, opts)
	if err != nil {
		return nil, err
	}
	m.done("readback")
	if err := VerifySource(db, dst); err != nil {
		return nil, err
	}
	commit, err := multi.Adopt(dst.DB(), res.Height, res.Timestamp)
	if err != nil {
		return nil, err
	}
	m.done("adopt")

	// The node checks the tables of a closed copy, then opens it again.
	closed = true
	if err := dst.Close(); err != nil {
		return nil, err
	}
	if dst, _, err = openWith("flat", dest, m.dst, pathConfig{}, false); err != nil {
		return nil, err
	}
	closed = false
	if err := checkCopyTables(ctx, dst.DB(), m.dst, filepath.Join(dest, "flat.db")); err != nil {
		return nil, err
	}
	m.done("tables")
	if _, err := verify.Check(ctx, dst.DB(), runtime.GOMAXPROCS(0)); err != nil {
		return nil, err
	}
	m.done("scan")

	for _, p := range m.phases {
		out.PauseSeconds += p.Seconds
	}

	// After U the node does this while blocks advance. It reads the source
	// without the path's help, as an independent check should.
	_, counts, err := Audit(ctx, db, dst.DB(), res.Height)
	for _, count := range counts {
		out.Records += count
	}
	if err != nil {
		return nil, err
	}
	m.done("compare")
	out.Height, out.Root = res.Height, fmt.Sprintf("%X", commit.Hash)
	out.Phases, out.MaxInFlight = m.phases, src.maxInFlight.Load()
	return out, nil
}

func latestCommit(db *dbm.PebbleDB) (*storetypes.CommitInfo, error) {
	scratch := dbm.NewMemDB()
	defer scratch.Close()
	info, err := loadSource(db, scratch, 0, true)
	if err != nil {
		return nil, err
	}
	kept := info.StoreInfos[:0]
	for _, s := range info.StoreInfos {
		if s.CommitId.Version != 0 || len(s.CommitId.Hash) != 0 {
			kept = append(kept, s)
		}
	}
	info.StoreInfos = kept
	return info, nil
}

// cheaperInOrder picks the stores whose node range takes less time to read at
// 240 MB/s than their live branches take at 9,000 reads a second.
func cheaperInOrder(db *pebble.DB) func(string, int64) (bool, error) {
	return func(store string, live int64) (bool, error) {
		size, err := db.EstimateDiskUsage([]byte("s/k:"+store+"/n"), []byte("s/k:"+store+"/o"))
		return float64(size)/240e6 < float64(live/2)/9000, err
	}
}

// checkCopyTables does what flatshadow's checkTables does to the copy.
func checkCopyTables(ctx context.Context, db *pebble.DB, fs vfs.FS, dir string) error {
	levels, err := db.SSTables()
	if err != nil {
		return err
	}
	for _, level := range levels {
		for _, table := range level {
			if err := ctx.Err(); err != nil {
				return err
			}
			file, err := fs.Open(filepath.Join(dir, table.BackingSSTNum.String()+".sst"))
			if err != nil {
				return err
			}
			readable, err := sstable.NewSimpleReadable(file)
			if err != nil {
				return errors.Join(err, file.Close())
			}
			reader, err := sstable.NewReader(readable, sstable.ReaderOptions{})
			if err != nil {
				return err
			}
			if err := errors.Join(reader.ValidateBlockChecksums(), reader.Close()); err != nil {
				return err
			}
		}
	}
	return nil
}

// smallSource commits size records and then rewrites some of them, so that the
// source holds nodes that the last root does not reach.
func smallSource(t *testing.T, size, versions int) string {
	t.Helper()
	dir := t.TempDir()
	db, err := dbm.NewPebbleDBWithOpts("application", dir, &pebble.Options{})
	require.NoError(t, err)
	c := newChain(t, db, true)
	r := rand.New(rand.NewSource(11))
	set := func(j int) {
		value := make([]byte, 20+r.Intn(200))
		r.Read(value)
		c.store.GetKVStore(c.keys["wasm"]).Set(binary.BigEndian.AppendUint64(nil, uint64(j)*2654435761), value)
	}
	for j := range size {
		set(j)
	}
	c.commit()
	for range versions - 1 {
		for range size / 20 {
			set(r.Intn(size))
		}
		c.commit()
	}
	require.NoError(t, db.DB().Flush())
	require.NoError(t, db.Close())
	return dir
}

// Every path must accept an equal copy with the same root, and leave the source
// files as they were.
func TestPathsAgree(t *testing.T) {
	dir := smallSource(t, 4000, 6)
	before := fileSums(t, filepath.Join(dir, "application.db"))
	var want *outcome
	for _, name := range append([]string{"base"}, sortedPaths()...) {
		t.Run(name, func(t *testing.T) {
			c := paths[name]
			c.shardRecords = 200
			if c.KeyOrder {
				c.want = func(store string, _ int64) (bool, error) { return store != "bank", nil }
			}
			got, err := runPath(t.Context(), c, dir, newProfFS(true, 0), t.TempDir())
			require.NoError(t, err)
			if want == nil {
				want = got
			}
			require.Equal(t, want.Root, got.Root)
			require.Equal(t, want.Records, got.Records)
			require.EqualValues(t, 6, got.Height)
			require.Greater(t, got.Records, int64(4000))
			for _, s := range got.Scan {
				require.Equal(t, s.Store == "bank", s.Skipped)
				if s.Store == "wasm" {
					require.Positive(t, s.DeadBranches)
					require.Positive(t, s.DeadLeaves)
					require.Equal(t, s.Live, s.Branches+s.Leaves-s.DeadBranches-s.DeadLeaves)
				}
			}
		})
	}
	require.Equal(t, before, fileSums(t, filepath.Join(dir, "application.db")))
}

func sortedPaths() []string {
	return slices.Sorted(maps.Keys(paths))
}

// damaged returns another value for one key.
type damaged struct {
	Source
	key []byte
}

func (d damaged) Get(key []byte) ([]byte, error) {
	raw, err := d.Source.Get(key)
	if err == nil && string(key) == string(d.key) {
		raw = append([]byte(nil), raw...)
		raw[len(raw)-1] ^= 1
	}
	return raw, err
}

// A changed branch must fail on every path that supplies its bytes another way.
func TestPathsRefuseDamage(t *testing.T) {
	dir := smallSource(t, 2000, 3)
	db, _, err := openWith("application", dir, newProfFS(true), pathConfig{}, true)
	require.NoError(t, err)
	defer db.Close()
	info, err := latestCommit(db)
	require.NoError(t, err)
	var tr *tree
	for _, s := range info.StoreInfos {
		if s.Name == "wasm" {
			tr, err = openTree(db, "wasm", info.Version, s.CommitId.Hash)
			require.NoError(t, err)
		}
	}
	root, err := tr.node(tr.root)
	require.NoError(t, err)
	refused := func(src Source) {
		t.Helper()
		_, err := Import(t.Context(), src, dbm.NewMemDB(), Options{Workers: 2, shardRecords: 200})
		require.ErrorContains(t, err, "does not match its hash")
	}
	ahead := newAheadSource(damaged{db, tr.dbKey('n', root.Left)}, 8, 200)
	defer ahead.wait()
	refused(ahead)

	// The table reads through an iterator, so damage what it holds.
	table, _, err := newBranchTable(t.Context(), db, info, func(string, int64) (bool, error) { return true, nil })
	require.NoError(t, err)
	kept := table.stores["s/k:wasm/"]
	i, ok := kept.find(root.Left)
	require.True(t, ok)
	raw := kept.at(i)
	raw[len(raw)-1] ^= 1
	refused(table)
}

func TestReadOnlySource(t *testing.T) {
	dir := smallSource(t, 100, 2)
	path := filepath.Join(dir, "application.db")
	fs := newProfFS(true)
	_, err := fs.Create(filepath.Join(path, "x"))
	require.ErrorIs(t, err, syscall.EROFS)
	require.ErrorIs(t, fs.Remove(filepath.Join(path, "CURRENT")), syscall.EROFS)
	require.ErrorIs(t, fs.Rename(filepath.Join(path, "CURRENT"), "x"), syscall.EROFS)
}

func TestPageSim(t *testing.T) {
	s := newPageSim(2 * pageSize)
	s.read(1, 0, 1, nil, false) // one read of two pages
	s.read(1, 0, 0, nil, false) // cached
	s.read(2, 0, 0, nil, false) // evicts one
	require.EqualValues(t, 2, s.ios)
	require.EqualValues(t, 3, s.pages)
	require.Len(t, s.cached, 2)
	all := newPageSim(0)
	all.read(1, 0, 2*maxIO-1, nil, false)
	require.EqualValues(t, 2, all.ios)

	d := &diskModel{latency: 5 * time.Millisecond, reads: 1000, bytes: 1e9}
	begin := time.Now()
	last := time.Time{}
	for range 10 {
		last = d.read(1)
	}
	require.InDelta(t, 15, last.Sub(begin).Milliseconds(), 2)
}

// TestProfile runs one path on a given source and prints one JSON line.
//
//	PROFILE_CACHES  page cache sizes to simulate, in MiB, 0 for unlimited
//	PROFILE_DISK    latency in µs, reads and MB per second, "1600,9000,240":
//	                delays the misses of the first cache
//	PROFILE_SCAN    "all" reads every store's nodes in key order
func TestProfile(t *testing.T) {
	source, name := os.Getenv("PROFILE_SOURCE"), os.Getenv("PROFILE_PATH")
	if source == "" {
		t.Skip("PROFILE_SOURCE is not set")
	}
	c, ok := paths[name]
	require.True(t, ok, "unknown path %q", name)
	if os.Getenv("PROFILE_SCAN") == "all" {
		c.want = func(string, int64) (bool, error) { return true, nil }
	}
	var limits []int64
	for _, s := range strings.FieldsFunc(os.Getenv("PROFILE_CACHES"), func(r rune) bool { return r == ',' }) {
		mib, err := strconv.ParseInt(s, 10, 64)
		require.NoError(t, err)
		limits = append(limits, mib<<20)
	}
	src := newProfFS(true, limits...)
	if spec := os.Getenv("PROFILE_DISK"); spec != "" {
		var us int64
		var reads, mb float64
		_, err := fmt.Sscanf(spec, "%d,%g,%g", &us, &reads, &mb)
		require.NoError(t, err)
		require.NotEmpty(t, limits, "PROFILE_DISK needs PROFILE_CACHES")
		src.disk = &diskModel{latency: time.Duration(us) * time.Microsecond, reads: reads, bytes: mb * 1e6}
	}
	group, err := os.ReadFile("/proc/self/cgroup")
	require.NoError(t, err)
	stat := "/sys/fs/cgroup" + strings.TrimSpace(string(group[strings.LastIndexByte(string(group), ':')+1:])) + "/cpu.stat"
	throttled := procField(stat, "nr_throttled")
	load, _ := os.ReadFile("/proc/loadavg")
	out, err := runPath(t.Context(), c, source, src, t.TempDir())
	require.NoError(t, err)
	line, err := json.Marshal(map[string]any{
		"path": name, "caches": os.Getenv("PROFILE_CACHES"), "disk": os.Getenv("PROFILE_DISK"),
		"gomaxprocs": runtime.GOMAXPROCS(0), "load": strings.TrimSpace(string(load)),
		"throttled": procField(stat, "nr_throttled") - throttled, "result": out,
	})
	require.NoError(t, err)
	fmt.Printf("PROFILE %s\n", line)
}
