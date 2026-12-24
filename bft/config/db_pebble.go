//go:build pebbledb

package config

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

// flushFailureLimit is how long flushes may keep failing before the process
// ends. Pebble retries a failed flush at once and loses nothing if one succeeds.
const flushFailureLimit = 10 * time.Second

func init() {
	openLoggedPebble = func(name, dir string, logger log.Logger) (dbm.DB, error) {
		opts := &pebble.Options{Logger: pebbleLogger{logger}}
		opts.EventListener = exitOnWriteFailure(opts.Logger, flushFailureLimit)
		return dbm.NewPebbleDBWithOpts(name, dir, opts)
	}
}

// exitOnWriteFailure ends the process, through logger.Fatalf, when the database
// can no longer accept writes. Otherwise the process stays up while every commit
// waits for the database.
func exitOnWriteFailure(logger pebble.Logger, limit time.Duration) *pebble.EventListener {
	var (
		mtx          sync.Mutex
		flushErr     error     // from FlushEnd, until BackgroundError confirms it
		flushFailed  bool      // whether the last flush failed
		failingSince time.Time // first of the flushes in a row that failed
		lastLog      time.Time
	)
	return &pebble.EventListener{
		// Pebble panics after this event and keeps its lock, so nothing can use
		// or close the database after that.
		WALCreated: func(info pebble.WALCreateInfo) {
			if info.Err != nil {
				logger.Fatalf("cannot create write-ahead log %s: %v", info.Path, info.Err)
			}
		},
		FlushBegin: func(pebble.FlushInfo) {
			mtx.Lock()
			defer mtx.Unlock()
			if !flushFailed {
				failingSince = time.Time{}
			}
			flushErr, flushFailed = nil, false
		},
		// A flush that succeeds without writing a table also has an error here, but
		// only a failed flush goes on to BackgroundError.
		FlushEnd: func(info pebble.FlushInfo) {
			mtx.Lock()
			defer mtx.Unlock()
			flushErr = info.Err
		},
		// Compactions report here too, possibly with the same error as a flush.
		BackgroundError: func(err error) {
			mtx.Lock()
			defer mtx.Unlock()
			if time.Since(lastLog) >= time.Second { // retries follow without a pause
				lastLog = time.Now()
				logger.Infof("background error: %v", err)
			}
			if flushErr == nil || !errors.Is(err, flushErr) {
				return
			}
			flushErr, flushFailed = nil, true
			if failingSince.IsZero() {
				failingSince = time.Now()
			}
			if failing := time.Since(failingSince); failing >= limit {
				logger.Fatalf("flushes have failed for %s: %v", failing.Round(time.Second), err)
			}
		},
	}
}

type pebbleLogger struct{ log.Logger }

func (logger pebbleLogger) Infof(format string, args ...any) {
	logger.Info(fmt.Sprintf(format, args...))
}

func (logger pebbleLogger) Fatalf(format string, args ...any) {
	logger.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}
