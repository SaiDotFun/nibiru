//go:build pebbledb

// Command flat-backfill extends the history of a flat database backward from
// the application database it was imported from, which it opens read-only. Stop
// the node first. Run it again after an interruption to continue.
//
//	go run -tags pebbledb ./lib/cosmos-sdk/store/flat/migrate/backfill/flat-backfill \
//	  -source ~/.nibid/data -dest /data/flat
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "flat-backfill:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) (err error) {
	flags := flag.NewFlagSet("flat-backfill", flag.ContinueOnError)
	source := flags.String("source", "", "directory holding application.db")
	backend := flags.String("backend", "pebbledb", "engine of application.db: pebbledb or goleveldb")
	dest := flags.String("dest", "", "directory holding flat.db")
	workers := flags.Int("workers", 4, "spans of heights to convert at once")
	cacheMiB := flags.Int64("cache-mib", 1024, "block cache for each Pebble database")
	maxIO := flags.Int("max-io", 0, "source reads plus records written per second (default: no limit)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *source == "" || *dest == "" {
		return errors.New("-source and -dest are required")
	}
	if *maxIO < 0 {
		return errors.New("-max-io must not be negative")
	}
	var limiter *rate.Limiter
	if *maxIO > 0 {
		// Timers are too coarse to pace single reads, so allow 50 ms at once.
		limiter = rate.NewLimiter(rate.Limit(*maxIO), max(*maxIO/20, 1))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	src, err := openSource(*backend, *source, *cacheMiB<<20)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer src.Close()
	cache := pebble.NewCache(*cacheMiB << 20)
	defer cache.Unref()
	dst, err := dbm.NewPebbleDBWithOpts("flat", *dest,
		&pebble.Options{ErrorIfNotExists: true, Cache: cache})
	if err != nil {
		return fmt.Errorf("open destination: %w", err)
	}
	defer func() { err = errors.Join(err, dst.Close()) }()

	if err := live.VerifySource(src, dst); err != nil {
		return fmt.Errorf("verify import source: %w", err)
	}

	start := time.Now()
	var reported time.Time
	var last backfill.Progress
	err = backfill.Run(ctx, backfill.Config{
		Source: src, Dest: dst.DB(), Workers: *workers, Limiter: limiter,
		OnPublish: func(p backfill.Progress) {
			last = p
			if time.Since(reported) >= 5*time.Second {
				reported = time.Now()
				fmt.Fprintf(out, "%7.1fs oldest height %d\n", time.Since(start).Seconds(), p.Oldest)
			}
		},
	})
	oldest, readErr := backfill.OldestReadable(dst.DB())
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	fmt.Fprintf(out, "oldest height %d: %d records from %d source reads in %.1fs\n",
		oldest, last.Records, last.Lookups, time.Since(start).Seconds())
	if errors.Is(err, backfill.ErrSourcePruned) {
		fmt.Fprintln(out, "the source has no older history:", err)
		return nil
	}
	return err
}

func openSource(backend, dir string, cacheBytes int64) (dbm.DB, error) {
	switch backend {
	case string(dbm.PebbleDBBackend):
		cache := pebble.NewCache(cacheBytes)
		defer cache.Unref()
		return dbm.NewPebbleDBWithOpts("application", dir,
			&pebble.Options{ReadOnly: true, ErrorIfNotExists: true, Cache: cache})
	case string(dbm.GoLevelDBBackend):
		return dbm.NewGoLevelDBWithOpts("application", dir,
			&opt.Options{ReadOnly: true, ErrorIfMissing: true})
	}
	return nil, fmt.Errorf("unsupported backend %q", backend)
}
