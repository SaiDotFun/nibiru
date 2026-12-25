//go:build pebbledb

package config

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/stretchr/testify/require"
)

var errNoSpace = errors.New("no space left on device")

// failingFS refuses to create files with the given extension while it is on.
type failingFS struct {
	vfs.FS
	ext string
	on  atomic.Bool
}

func (fs *failingFS) Create(name string) (vfs.File, error) {
	if fs.on.Load() && strings.HasSuffix(name, fs.ext) {
		return nil, errNoSpace
	}
	return fs.FS.Create(name)
}

// exitRecorder stands in for the logger that ends the process.
type exitRecorder struct{ exits chan string }

func (exitRecorder) Infof(string, ...any) {}

func (r exitRecorder) Fatalf(format string, args ...any) {
	select {
	case r.exits <- fmt.Sprintf(format, args...):
	default:
	}
}

func openFailing(t *testing.T, ext string, limit time.Duration) (*pebble.DB, *failingFS, chan string) {
	t.Helper()
	fs := &failingFS{FS: vfs.NewMem(), ext: ext}
	logger := exitRecorder{make(chan string, 1)}
	db, err := pebble.Open("db", &pebble.Options{
		FS: fs, Logger: logger, EventListener: exitOnWriteFailure(logger, limit),
	})
	require.NoError(t, err)
	require.NoError(t, db.Set([]byte("key"), []byte("value"), pebble.Sync))
	fs.on.Store(true)
	return db, fs, logger.exits
}

func TestPebbleExitsWhenFlushesKeepFailing(t *testing.T) {
	const limit = 200 * time.Millisecond
	db, fs, exits := openFailing(t, ".sst", limit)
	start := time.Now()
	flushed, err := db.AsyncFlush()
	require.NoError(t, err)
	select {
	case msg := <-exits:
		require.Contains(t, msg, errNoSpace.Error())
		require.GreaterOrEqual(t, time.Since(start), limit)
	case <-time.After(10 * time.Second):
		t.Fatal("no exit although every flush failed")
	}
	fs.on.Store(false)
	<-flushed
	require.NoError(t, db.Close())
}

func TestPebbleRecoversFromShortFlushFailure(t *testing.T) {
	db, fs, exits := openFailing(t, ".sst", 10*time.Second)
	for range 2 { // a success in between starts the count again
		fs.on.Store(true)
		require.NoError(t, db.Set([]byte("key"), []byte("value"), pebble.Sync))
		flushed, err := db.AsyncFlush()
		require.NoError(t, err)
		time.Sleep(100 * time.Millisecond)
		fs.on.Store(false)
		<-flushed
	}
	require.Empty(t, exits)
	value, closer, err := db.Get([]byte("key"))
	require.NoError(t, err)
	require.Equal(t, "value", string(value))
	require.NoError(t, closer.Close())
	require.NoError(t, db.Close())
}

func TestPebbleExitsWhenLogCannotBeCreated(t *testing.T) {
	db, _, exits := openFailing(t, ".log", time.Hour)
	// Pebble panics after the event. In the daemon the process has ended by then.
	require.Panics(t, func() { _, _ = db.AsyncFlush() })
	require.Len(t, exits, 1)
	require.Contains(t, <-exits, errNoSpace.Error())
}

// flushEvents calls the listener in the order in which Pebble does.
func flushEvents(limit time.Duration) (listener *pebble.EventListener, failedFlush func(), exits chan string) {
	logger := exitRecorder{make(chan string, 1)}
	listener = exitOnWriteFailure(logger, limit)
	return listener, func() {
		listener.FlushBegin(pebble.FlushInfo{})
		listener.FlushEnd(pebble.FlushInfo{Err: errNoSpace})
		listener.BackgroundError(errNoSpace)
	}, logger.exits
}

// A flush can succeed without writing a table. It still ends a row of failures.
func TestPebbleEmptyFlushEndsRowOfFailures(t *testing.T) {
	const limit = 50 * time.Millisecond
	listener, failedFlush, exits := flushEvents(limit)
	failedFlush()
	listener.FlushBegin(pebble.FlushInfo{})
	listener.FlushEnd(pebble.FlushInfo{Err: errors.New("pebble: empty table")})
	time.Sleep(2 * limit)
	failedFlush()
	require.Empty(t, exits)

	time.Sleep(2 * limit)
	failedFlush() // the second failure in a row, after the limit
	require.Len(t, exits, 1)
}

// A compaction can fail with the same error while a flush is being retried.
func TestPebbleCompactionErrorIsNotAFlushFailure(t *testing.T) {
	const limit = 50 * time.Millisecond
	listener, failedFlush, exits := flushEvents(limit)
	failedFlush()
	time.Sleep(2 * limit)
	listener.BackgroundError(errNoSpace) // before the retry
	listener.FlushBegin(pebble.FlushInfo{})
	listener.BackgroundError(errNoSpace) // during the retry
	listener.FlushEnd(pebble.FlushInfo{})
	listener.BackgroundError(errNoSpace) // after it succeeded
	require.Empty(t, exits)
}
