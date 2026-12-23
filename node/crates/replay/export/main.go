// Command export replays a stopped Go node's blocks through the Go application
// and records every request, response and state change, for another
// implementation to repeat. ../FORMAT.md describes the output.
//
//	go run -tags pebbledb ./node/crates/replay/export -home /copy/home -out /tmp/trace
//
// It reads the block and state databases and genesis.json from -home, and runs
// the application in memory from genesis. It fails if the application does not
// reach the hashes that the chain committed. After each transaction it reads
// the whole state, so it is for localnets.
//
// One build may play the binaries before and after an upgrade, switched by an
// environment variable. -unset-at 47:NAME runs with NAME=1 up to block 46, and
// then opens the application again without it.
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
)

func main() {
	home := flag.String("home", "", "home of a stopped node")
	out := flag.String("out", "", "directory to create for the trace")
	backend := flag.String("backend", "pebbledb", "db_backend of that node; pebbledb needs -tags pebbledb")
	from := flag.Int64("from", 0, "first block to record; the default is genesis and every block")
	to := flag.Int64("to", 0, "last block to record; the default is the last one committed")
	unsetAt := flag.String("unset-at", "", "HEIGHT:NAME, the block before which to restart without environment variable NAME")
	flag.Parse()
	if *home == "" || *out == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*home, *out, *backend, *unsetAt, *from, *to); err != nil {
		fmt.Fprintln(os.Stderr, "export:", err)
		os.Exit(1)
	}
}

func run(home, out, backend, unsetAt string, from, to int64) (err error) {
	var restart int64
	var variable string
	if unsetAt != "" {
		height, name, _ := strings.Cut(unsetAt, ":")
		if restart, err = strconv.ParseInt(height, 10, 64); err != nil || name == "" {
			return fmt.Errorf("-unset-at %q is not HEIGHT:NAME", unsetAt)
		}
		variable = name
		if err := os.Setenv(variable, "1"); err != nil {
			return err
		}
	}
	c, err := openChain(home, backend)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.close()) }()

	first := c.genesis.InitialHeight
	if to == 0 {
		to = c.tip.LastBlockHeight
	}
	if from == 0 {
		from = first
	}
	if from < first || to < from || to > c.tip.LastBlockHeight {
		return fmt.Errorf("blocks %d to %d are not within %d to %d", from, to, first, c.tip.LastBlockHeight)
	}

	// The application locks a Wasm directory in its home.
	appHome, err := os.MkdirTemp("", "replay-export-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(appHome)
	a := newApplication(appHome, c.genesis.ChainID, dbm.NewMemDB())

	if err := os.Mkdir(out, 0o755); err != nil {
		return err
	}
	file, err := os.Create(filepath.Join(out, "trace.bin"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	w := bufio.NewWriter(file)
	if err := writeFrame(w, 'S', []byte(strings.Join(a.storeNames(), "\n"))); err != nil {
		return err
	}

	request := c.initChain()
	response, err := a.server.InitChain(context.Background(), request)
	if err != nil {
		return err
	}
	if from == first {
		a.capture(a.app.NewContext(false, cmtproto.Header{}))
		if err := a.record(w, 'I', request, 'i', response); err != nil {
			return err
		}
	}
	if restart != 0 && (restart <= first || restart > to) {
		return fmt.Errorf("no restart is possible at height %d", restart)
	}
	for height := first; height <= to; height++ {
		if height == restart {
			if err := os.Unsetenv(variable); err != nil {
				return err
			}
			oldHome := appHome
			if appHome, err = os.MkdirTemp("", "replay-export-"); err != nil {
				return err
			}
			defer os.RemoveAll(appHome)
			if a, err = a.restart(oldHome, appHome, c.genesis.ChainID); err != nil {
				return err
			}
		}
		if height == from && from != first {
			if err := a.exportState(filepath.Join(out, "state.jsonl"), height-1); err != nil {
				return err
			}
		}
		request, err := c.finalizeBlock(height)
		if err != nil {
			return err
		}
		a.recording = height >= from
		response, err := a.server.FinalizeBlock(context.Background(), request)
		if err != nil {
			return fmt.Errorf("height %d: %w", height, err)
		}
		if err := c.check(height, response); err != nil {
			return err
		}
		if a.recording {
			if err := a.record(w, 'B', request, 'R', response); err != nil {
				return err
			}
		}
		if _, err := a.server.Commit(context.Background(), &abci.RequestCommit{}); err != nil {
			return fmt.Errorf("commit %d: %w", height, err)
		}
	}
	if err := writeFrame(w, '.', binary.BigEndian.AppendUint64(nil, uint64(to))); err != nil {
		return err
	}
	// The Wasm VM keeps code outside the stores.
	code := os.DirFS(filepath.Join(appHome, "data", "wasm", "state", "wasm"))
	if err := os.CopyFS(filepath.Join(out, "wasm"), code); err != nil {
		return err
	}
	return w.Flush()
}
