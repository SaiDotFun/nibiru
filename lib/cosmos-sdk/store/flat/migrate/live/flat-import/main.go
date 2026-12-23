//go:build pebbledb

// Command flat-import builds a flat database from a stopped node's application
// database, which it opens read-only. Run it again after an interruption to
// continue.
//
//	go run -tags pebbledb ./lib/cosmos-sdk/store/flat/migrate/live/flat-import \
//	  -source ~/.nibid/data -dest /data/flat
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/cockroachdb/pebble"
	"github.com/syndtr/goleveldb/leveldb/opt"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "flat-import:", err)
		os.Exit(1)
	}
}

func run() error {
	source := flag.String("source", "", "directory holding application.db")
	backend := flag.String("backend", "pebbledb", "engine of application.db: pebbledb or goleveldb")
	dest := flag.String("dest", "", "directory to create flat.db in")
	height := flag.Int64("height", 0, "height to import (default: latest)")
	workers := flag.Int("workers", 0, "subtrees to handle at once (default: half the CPUs)")
	cacheMiB := flag.Int64("cache-mib", 1024, "block cache for each Pebble database")
	flag.Parse()
	if *source == "" || *dest == "" {
		return errors.New("-source and -dest are required")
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
	dst, err := dbm.NewPebbleDBWithOpts("flat", *dest, &pebble.Options{Cache: cache})
	if err != nil {
		return fmt.Errorf("open destination: %w", err)
	}
	defer dst.Close()

	start := time.Now()
	var phase string
	var reported time.Time
	res, err := live.Import(ctx, src, dst, live.Options{
		Height:  *height,
		Workers: *workers,
		Progress: func(p live.Progress) {
			if p.Phase == phase && p.Done < p.Total && time.Since(reported) < 5*time.Second {
				return
			}
			phase, reported = p.Phase, time.Now()
			fmt.Printf("%7.1fs %s %d/%d\n", time.Since(start).Seconds(), p.Phase, p.Done, p.Total)
		},
	})
	if err != nil {
		return err
	}
	var records, size int64
	for _, s := range res.Stores {
		records, size = records+s.Records, size+s.Bytes
		fmt.Printf("%-24s %10d records %14d bytes\n", s.Name, s.Records, s.Bytes)
	}
	fmt.Printf("height %d app hash %X: %d stores, %d records, %d bytes in %.1fs\n",
		res.Height, res.AppHash, len(res.Stores), records, size, time.Since(start).Seconds())
	return nil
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
