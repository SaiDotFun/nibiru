//go:build linux && wasmbench

package keeper_test

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSaiSweepProfile(t *testing.T) {
	p := newSweepProfile(t)
	if p == nil {
		t.Skip("set WBB_PROFILE_CONTROL, WBB_PROFILE_ALLOC, or WBB_PROFILE_METRICS")
	}
	artifacts := loadSweepArtifacts(t, saiSweepArtifactDir(t))
	workload := saiSweepWorkloads[0]
	require.Equal(t, "w1", workload.name)
	n := 30
	if raw := os.Getenv("WBB_PROFILE_SAMPLES"); raw != "" {
		var err error
		n, err = strconv.Atoi(raw)
		require.NoError(t, err)
		require.Positive(t, n)
	}

	var expected saiSweepHashes
	for i := -5; i < n; i++ {
		jitStart := p.jitOffset(t)
		sample := newSaiSweepSample(t, artifacts, workload, sweepPebble)
		var hashes saiSweepHashes
		if i < 0 {
			_, hashes = measureSaiSweep(t, sample, workload)
		} else {
			_, hashes = measureSaiSweepWith(t, sample, workload, func(run func()) time.Duration {
				if i == 0 {
					p.allocSnapshot(t, "before")
				}
				elapsed := p.sample(t, i, run)
				if p.jit != "" {
					fmt.Printf("WBB_JIT %d %d %d\n", i, jitStart, p.jitOffset(t))
				}
				if i == 0 {
					p.allocSnapshot(t, "after")
				}
				return elapsed
			})
		}
		sample.close()
		if i == -5 {
			expected = hashes
			t.Logf("store=%s events=%x perp=%x vault=%x trader=%x",
				sweepPebble, hashes.Events, hashes.Perp, hashes.Vault, hashes.Trader)
		}
		require.Equal(t, expected, hashes, "event and state hashes at sample %d", i)
	}
}

type sweepProfile struct {
	control *os.File
	ack     *bufio.Reader
	alloc   string
	jit     string
}

// Capture allocation profiles in their own process so forced collections
// stay outside perf and GC timing runs.
func newSweepProfile(t *testing.T) *sweepProfile {
	controlPath := os.Getenv("WBB_PROFILE_CONTROL")
	ackPath := os.Getenv("WBB_PROFILE_ACK")
	allocPath := os.Getenv("WBB_PROFILE_ALLOC")
	metrics := os.Getenv("WBB_PROFILE_METRICS")
	if controlPath == "" && ackPath == "" && allocPath == "" && metrics == "" {
		return nil
	}
	p := &sweepProfile{alloc: allocPath, jit: os.Getenv("WBB_JIT_RANGES")}
	require.False(t, allocPath != "" && (controlPath != "" || metrics != ""),
		"allocation profiling requires its own process")
	require.Equal(t, controlPath != "", ackPath != "", "provide both perf control paths")
	if controlPath != "" {
		control, err := os.OpenFile(controlPath, os.O_WRONLY, 0)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, control.Close()) })
		ack, err := os.Open(ackPath)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, ack.Close()) })
		p.control, p.ack = control, bufio.NewReader(ack)

		maps, err := os.ReadFile("/proc/self/maps")
		require.NoError(t, err)
		reported := make(map[string]bool)
		for _, line := range strings.Split(string(maps), "\n") {
			fields := strings.SplitN(line, "/", 2)
			if len(fields) == 2 && strings.HasPrefix(filepath.Base(fields[1]), "libwasmvm.") {
				path := "/" + fields[1]
				if !reported[path] {
					fmt.Printf("WBB_LIB %s\n", path)
					reported[path] = true
				}
			}
		}
	}
	return p
}

func (p *sweepProfile) jitOffset(t *testing.T) int64 {
	t.Helper()
	if p.jit == "" {
		return 0
	}
	info, err := os.Stat(p.jit)
	require.NoError(t, err)
	return info.Size()
}

func (p *sweepProfile) enable(t *testing.T, enabled bool) {
	if p.control == nil {
		return
	}
	command := "disable\n"
	if enabled {
		command = "enable\n"
	}
	_, err := p.control.WriteString(command)
	require.NoError(t, err)
	ack, err := p.ack.ReadString('\n')
	require.NoError(t, err)
	// perf writes an acknowledgement as a NUL-terminated string.
	require.Equal(t, "ack\n", strings.TrimPrefix(ack, "\x00"))
}

func (p *sweepProfile) sample(t *testing.T, i int, run func()) time.Duration {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	pid, tid := os.Getpid(), unix.Gettid()
	var before, after unix.Rusage
	var start, stop unix.Timespec
	var memBefore, memAfter runtime.MemStats
	if p.alloc != "" {
		runtime.ReadMemStats(&memBefore)
	}
	p.enable(t, true)
	require.NoError(t, unix.Getrusage(unix.RUSAGE_THREAD, &before))
	startErr := unix.ClockGettime(unix.CLOCK_MONOTONIC, &start)
	run()
	stopErr := unix.ClockGettime(unix.CLOCK_MONOTONIC, &stop)
	usageErr := unix.Getrusage(unix.RUSAGE_THREAD, &after)
	p.enable(t, false)
	require.NoError(t, startErr)
	require.NoError(t, stopErr)
	require.NoError(t, usageErr)
	if p.alloc != "" {
		runtime.ReadMemStats(&memAfter)
	}
	elapsed := stop.Nano() - start.Nano()
	user := after.Utime.Nano() - before.Utime.Nano()
	system := after.Stime.Nano() - before.Stime.Nano()
	if p.control != nil {
		fmt.Printf("WBB_PROFILE start %d %d %d\nWBB_PROFILE stop %d %d %d\n",
			start.Nano(), pid, tid, stop.Nano(), pid, tid)
	}
	fmt.Printf("WBB_SWEEP sample=%d wall_ns=%d caller_user_ns=%d caller_system_ns=%d offcpu_ns=%d alloc_bytes=%d\n",
		i, elapsed, user, system, max(0, elapsed-user-system), memAfter.TotalAlloc-memBefore.TotalAlloc)
	return time.Duration(elapsed)
}

func (p *sweepProfile) allocSnapshot(t *testing.T, suffix string) {
	if p.alloc == "" {
		return
	}
	// runtime.MemProfile may lag frees by two GC cycles.
	runtime.GC()
	runtime.GC()
	file, err := os.Create(p.alloc + "." + suffix + ".pprof")
	require.NoError(t, err)
	err = pprof.Lookup("allocs").WriteTo(file, 0)
	closeErr := file.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
}
