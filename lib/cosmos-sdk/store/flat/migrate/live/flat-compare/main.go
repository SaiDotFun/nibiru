//go:build pebbledb

// Command flat-compare compares a stopped node's flat.db with its IAVL
// application.db, at the lower of their two heights. It opens both read-only.
// It exits with 0 if they are equal, 1 if they differ and 2 on any other error.
//
//	go run -tags pebbledb ./lib/cosmos-sdk/store/flat/migrate/live/flat-compare \
//	  -workers 2 ~/.nibid/data
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
)

func main() {
	err := run(os.Args[1:], os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "flat-compare:", err)
	}
	os.Exit(exitCode(err))
}

func exitCode(err error) int {
	var diff *live.Difference
	switch {
	case err == nil:
		return 0
	case errors.As(err, &diff):
		return 1
	}
	return 2
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("flat-compare", flag.ContinueOnError)
	workers := flags.Int("workers", 1, "subtrees to read at once")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: flat-compare [-workers N] DATA")
	}
	app, err := open("application", flags.Arg(0))
	if err != nil {
		return err
	}
	defer app.Close()
	copied, err := open("flat", flags.Arg(0))
	if err != nil {
		return err
	}
	defer copied.Close()

	coverage, err := history.ReadCoverage(copied.DB())
	if err != nil {
		return err
	}
	latest := rootmulti.GetLatestVersion(app)
	height := min(latest, coverage.Tip)
	fmt.Fprintf(out, "application.db at %d, flat.db at %d, comparing at %d\n", latest, coverage.Tip, height)
	start := time.Now()
	records, err := live.Compare(context.Background(), app, copied.DB(), height, live.CompareOptions{Workers: *workers})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "equal: %d records in %.1fs\n", records, time.Since(start).Seconds())
	return nil
}

func open(name, dir string) (*dbm.PebbleDB, error) {
	db, err := dbm.NewPebbleDBWithOpts(name, dir, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true})
	if err != nil {
		return nil, fmt.Errorf("open %s.db: %w", name, err)
	}
	return db, nil
}
