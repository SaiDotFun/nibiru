// Command searchbench compares transaction search servers on generated blocks.
// See README.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"
)

func main() {
	commands := map[string]func([]string) error{"serve": serve, "dump": dump, "diff": diff, "check": check, "live": live, "mem": mem}
	names := slices.Sorted(maps.Keys(commands))
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		fmt.Fprintf(os.Stderr, "usage: searchbench %v [flags]\n", names)
		os.Exit(2)
	}
	if err := commands[os.Args[1]](os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "searchbench:", err)
		os.Exit(1)
	}
}

func chainFlags(flags *flag.FlagSet) (*Chain, *int64) {
	chain := &Chain{ID: "search-bench-1", Accounts: 300, Contract: 20}
	flags.Uint64Var(&chain.Seed, "seed", 1, "generator seed")
	flags.IntVar(&chain.MeanTxs, "mean-txs", 8, "mean transactions in a non-empty block")
	blocks := flags.Int64("blocks", 1000, "number of searchable blocks")
	return chain, blocks
}

// openFilled opens the stores and generates the blocks they lack.
func openFilled(chain Chain, backend, dir string, blocks int64) (*Node, error) {
	if chain.MeanTxs < 1 || blocks < 1 {
		return nil, errors.New("blocks and mean-txs must be positive")
	}
	node, err := OpenNode(chain, backend, dir)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	for node.Indexed() < blocks {
		if err := node.Commit(); err != nil {
			return nil, errors.Join(err, node.Close())
		}
		if height := node.Indexed(); height%2000 == 0 && height > 0 {
			fmt.Fprintf(os.Stderr, "generated %d blocks in %s\n", height, time.Since(start).Round(time.Second))
		}
	}
	return node, nil
}

func nodeFlags(flags *flag.FlagSet) (backend, dir *string) {
	return flags.String("db", "goleveldb", "database backend; pebbledb needs a build with -tags pebbledb"),
		flags.String("dir", "", "store directory, kept between runs; empty means memory")
}

func serve(args []string) (err error) {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	chain, blocks := chainFlags(flags)
	backend, dir := nodeFlags(flags)
	listen := flags.String("listen", "127.0.0.1:26957", "address to serve the RPC routes on")
	interval := flags.Duration("interval", 0, "commit a new block this often")
	_ = flags.Parse(args)

	node, err := openFilled(*chain, *backend, *dir, *blocks)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, node.Close()) }()
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stderr, "serving heights 1 to %d on %s\n", node.Indexed(), listener.Addr())
	return node.Serve(ctx, listener, *interval)
}

func dump(args []string) (err error) {
	flags := flag.NewFlagSet("dump", flag.ExitOnError)
	chain, blocks := chainFlags(flags)
	backend, dir := nodeFlags(flags)
	_ = flags.Parse(args)
	node, err := openFilled(*chain, *backend, *dir, *blocks)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, node.Close()) }()
	return node.Dump(os.Stdout)
}

func diff(args []string) error {
	flags := flag.NewFlagSet("diff", flag.ExitOnError)
	chain, blocks := chainFlags(flags)
	calls := flags.Int("n", 2000, "number of requests")
	seed := flags.Uint64("query-seed", 1, "request seed")
	show := flags.Int("show", 10, "mismatches to print")
	_ = flags.Parse(args)
	if flags.NArg() != 2 {
		return errors.New("usage: searchbench diff [flags] REFERENCE_URL CANDIDATE_URL")
	}
	report, err := compareRequests(NewClient(flags.Arg(0)), NewClient(flags.Arg(1)), NewQueries(*chain, *blocks, *seed), *calls)
	if err != nil {
		return err
	}
	return report.print(*show)
}

func mem(args []string) error {
	flags := flag.NewFlagSet("mem", flag.ExitOnError)
	label := flags.String("label", "", "name of the server in the results")
	address := flags.String("url", "http://127.0.0.1:26957", "address the command serves")
	perPage := flags.Int("per-page", 30, "fixed page size")
	calls := flags.Int("n", 10, "requests for each measurement")
	parallel := flags.Int("parallel", 4, "clients in the concurrent measurements")
	_ = flags.Parse(args)
	command := flags.Args()
	if *label == "" || len(command) == 0 {
		return errors.New("usage: searchbench mem -label NAME [flags] -- COMMAND [ARGS]")
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	for _, query := range tierQueries() {
		total := 0
		for _, run := range []struct {
			position string
			clients  int
		}{{"first", 1}, {"last", 1}, {"first", *parallel}} {
			page := 1
			if run.position == "last" {
				page = max(1, (total+*perPage-1)/(*perPage))
			}
			params := map[string]any{"query": query, "per_page": strconv.Itoa(*perPage), "page": strconv.Itoa(page), "order_by": "asc"}
			m, err := Measure(*label, *address, command, params, run.clients, *calls)
			if err != nil {
				return err
			}
			m.Position, total = run.position, m.Total
			if err := encoder.Encode(m); err != nil {
				return err
			}
		}
	}
	return nil
}
