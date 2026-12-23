//go:build pebbledb

// Command flat-import turns a stopped node's IAVL application database into a
// flat database, DEST/flat.db, whose first commit is the imported height. It
// opens the source read-only. Run it again after an interruption to continue.
//
// Before that first commit, it requires the source's app hash to be the one the
// node's own state.db or blockstore.db expects.
//
//	go run -tags pebbledb ./lib/cosmos-sdk/store/flat/migrate/live/flat-import \
//	  -source ~/.nibid/data -dest /data/flat
package main

import (
	"cmp"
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

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "flat-import:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("flat-import", flag.ContinueOnError)
	source := flags.String("source", "", "the node's data directory, with application.db, state.db and blockstore.db")
	backend := flags.String("backend", "pebbledb", "engine of application.db: pebbledb or goleveldb")
	dest := flags.String("dest", "", "directory to create flat.db in")
	consensusBackend := flags.String("consensus-backend", "", "engine of state.db and blockstore.db (default: -backend)")
	height := flags.Int64("height", 0, "height to import (default: latest)")
	workers := flags.Int("workers", 0, "subtrees to handle at once (default: half the CPUs)")
	cacheMiB := flags.Int64("cache-mib", 1024, "block cache for each Pebble database")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *source == "" || *dest == "" {
		return errors.New("-source and -dest are required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	src, err := openReadOnly(*backend, "application", *source, *cacheMiB<<20)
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
			fmt.Fprintf(out, "%7.1fs %s %d/%d\n", time.Since(start).Seconds(), p.Phase, p.Done, p.Total)
		},
	})
	if err != nil {
		return err
	}
	adopted, err := adopt(dst.DB(), res, func() error {
		return checkNode(cmp.Or(*consensusBackend, *backend), *source, res)
	})
	if err != nil {
		return err
	}
	var records, size int64
	for _, s := range res.Stores {
		records, size = records+s.Records, size+s.Bytes
		fmt.Fprintf(out, "%-24s %10d records %14d bytes\n", s.Name, s.Records, s.Bytes)
	}
	fmt.Fprintf(out, "%d stores, %d records, %d bytes in %.1fs\n",
		len(res.Stores), records, size, time.Since(start).Seconds())
	fmt.Fprintf(out, "height         %d\n"+
		"IAVL app hash  %X  (app_hash in the header of block %d)\n"+
		"flat app hash  %X  (in no header; the same for every import of this height)\n",
		res.Height, res.AppHash, res.Height+1, adopted.Hash)
	return nil
}

// adopt makes the imported height the flat store's first commit. On a rerun it
// returns the commit made earlier.
func adopt(db *pebble.DB, res *live.Result, check func() error) (types.CommitID, error) {
	raw, closer, err := db.Get(history.CommitInfoKey(res.Height))
	if errors.Is(err, pebble.ErrNotFound) {
		if err := check(); err != nil {
			return types.CommitID{}, fmt.Errorf("not adopted: %w", err)
		}
		// Refuses if a later commit exists, whose node pruned this one.
		return multi.Adopt(db, res.Height, res.Timestamp)
	}
	if err != nil {
		return types.CommitID{}, err
	}
	defer closer.Close()
	var info types.CommitInfo
	if err := info.Unmarshal(raw); err != nil {
		return types.CommitID{}, fmt.Errorf("flat commit info: %w", err)
	}
	return info.CommitID(), nil
}

func checkNode(backend, dir string, res *live.Result) error {
	state, err := openReadOnly(backend, "state", dir, 8<<20)
	if err != nil {
		return fmt.Errorf("open state.db: %w", err)
	}
	defer state.Close()
	blocks, err := openReadOnly(backend, "blockstore", dir, 8<<20)
	if err != nil {
		return fmt.Errorf("open blockstore.db: %w", err)
	}
	defer blocks.Close()
	return checkConsensus(state, blocks, res.Height, res.AppHash)
}

func openReadOnly(backend, name, dir string, cacheBytes int64) (dbm.DB, error) {
	switch backend {
	case string(dbm.PebbleDBBackend):
		cache := pebble.NewCache(cacheBytes)
		defer cache.Unref()
		return dbm.NewPebbleDBWithOpts(name, dir,
			&pebble.Options{ReadOnly: true, ErrorIfNotExists: true, Cache: cache})
	case string(dbm.GoLevelDBBackend):
		return dbm.NewGoLevelDBWithOpts(name, dir,
			&opt.Options{ReadOnly: true, ErrorIfMissing: true})
	}
	return nil, fmt.Errorf("unsupported backend %q", backend)
}
