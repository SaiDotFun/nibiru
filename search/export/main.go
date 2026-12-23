// Command export streams indexed history from a stopped node's block and state
// stores, so a search service can be filled without RPC requests.
//
// Run it on a copy of a node's data directory. Both databases open read-only,
// and a directory that a running node holds is refused by its lock.
//
// It writes frames to stdout: a type byte, a big-endian uint32 length and the
// payload.
//
//	'L'  the highest committed height as a big-endian uint64, once, at the start
//	'B'  one block in the encoding of search/crates/codec
//	'.'  the end of a request
//	'E'  the end of a request that failed, with the reason as text
//
// Each line on stdin asks for a range, such as "1000 1999", and is answered in
// height order. Any range can be asked for again, which is how a reader
// resumes. The program exits when stdin closes.
//
//	echo "1 1000" | export -data /copy/data > blocks.bin
package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/syndtr/goleveldb/leveldb/opt"

	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/search/record"
)

// openers opens a database read-only, by the node's db_backend name.
var openers = map[string]func(name, dir string) (dbm.DB, error){
	"goleveldb": func(name, dir string) (dbm.DB, error) {
		return dbm.NewGoLevelDBWithOpts(name, dir, &opt.Options{ReadOnly: true})
	},
}

func main() {
	data := flag.String("data", "", "data directory of a stopped node copy")
	backend := flag.String("backend", "pebbledb", "db_backend of that node")
	flag.Parse()
	if err := run(*data, *backend, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "export:", err)
		os.Exit(1)
	}
}

func run(data, backend string, in io.Reader, out io.Writer) error {
	h, err := openHistory(data, backend)
	if err != nil {
		return err
	}
	defer h.Close()
	return h.serve(in, out)
}

type history struct {
	dbs    []dbm.DB
	blocks *store.BlockStore
	states sm.Store
	state  sm.State
	latest int64
}

func openHistory(data, backend string) (*history, error) {
	open, ok := openers[backend]
	if !ok {
		return nil, fmt.Errorf("backend %q is not in this build; pebbledb needs -tags pebbledb", backend)
	}
	h := new(history)
	for _, name := range []string{"blockstore", "state"} {
		db, err := open(name, data)
		if err != nil {
			h.Close()
			return nil, fmt.Errorf("open %s in %q: %w", name, data, err)
		}
		h.dbs = append(h.dbs, db)
	}
	h.blocks = store.NewBlockStore(h.dbs[0])
	h.states = sm.NewStore(h.dbs[1], sm.StoreOptions{})
	state, err := h.states.Load()
	if err != nil {
		h.Close()
		return nil, err
	}
	h.state = state
	// A crash can leave a saved block that was never committed.
	h.latest = min(h.blocks.Height(), state.LastBlockHeight)
	return h, nil
}

func (h *history) Close() {
	for _, db := range h.dbs {
		db.Close()
	}
}

func (h *history) serve(in io.Reader, out io.Writer) error {
	w := bufio.NewWriterSize(out, 1<<20)
	heights := binary.BigEndian.AppendUint64(nil, uint64(h.blocks.Base()))
	heights = binary.BigEndian.AppendUint64(heights, uint64(h.latest))
	if err := writeFrame(w, 'L', heights); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	lines := bufio.NewScanner(in)
	for lines.Scan() {
		var from, to int64
		if _, err := fmt.Sscanf(lines.Text(), "%d %d", &from, &to); err != nil {
			return fmt.Errorf("request %q is not two heights", lines.Text())
		}
		if err := h.stream(w, from, to); err != nil {
			return err
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	return lines.Err()
}

type encoded struct {
	bytes []byte
	err   error
}

// stream answers one request. Blocks load in parallel and are written in order.
func (h *history) stream(w io.Writer, from, to int64) error {
	next := make(chan chan encoded, 2*runtime.GOMAXPROCS(0))
	stop := make(chan struct{})
	// An early return must not leave loads running: the caller closes the
	// databases next.
	var loading sync.WaitGroup
	defer loading.Wait()
	defer close(stop)
	loading.Add(1)
	go func() {
		defer loading.Done()
		defer close(next)
		for height := from; height <= to; height++ {
			result := make(chan encoded, 1)
			select {
			case next <- result:
			case <-stop:
				return
			}
			loading.Add(1)
			go func() {
				defer loading.Done()
				bytes, err := h.encode(height)
				result <- encoded{bytes, err}
			}()
		}
	}()
	for result := range next {
		block := <-result
		if block.err != nil {
			return writeFrame(w, 'E', []byte(block.err.Error()))
		}
		if err := writeFrame(w, 'B', block.bytes); err != nil {
			return err
		}
	}
	return writeFrame(w, '.', nil)
}

func writeFrame(w io.Writer, kind byte, payload []byte) error {
	head := binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(payload)))
	if _, err := w.Write(head); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// encode loads a block and its results, and checks that they belong together.
func (h *history) encode(height int64) ([]byte, error) {
	if height > h.latest {
		return nil, fmt.Errorf("height %d is above the last committed height %d", height, h.latest)
	}
	block, err := h.blocks.ReadBlock(height)
	if err != nil {
		return nil, err
	}
	if block == nil {
		return nil, fmt.Errorf("no block at height %d; the store starts at %d", height, h.blocks.Base())
	}
	response, err := h.states.LoadFinalizeBlockResponse(height)
	if err != nil {
		return nil, err
	}
	if len(block.Txs) != len(response.TxResults) {
		return nil, fmt.Errorf("height %d has %d transactions and %d results", height, len(block.Txs), len(response.TxResults))
	}
	// The next header commits to these results.
	want := h.state.LastResultsHash
	if height != h.state.LastBlockHeight {
		meta := h.blocks.LoadBlockMeta(height + 1)
		if meta == nil {
			return nil, fmt.Errorf("no header at height %d to check the results of %d", height+1, height)
		}
		want = meta.Header.LastResultsHash
	}
	if got := sm.TxResultsHash(response.TxResults); !bytes.Equal(got, want) {
		return nil, fmt.Errorf("results at height %d hash to %X, but the chain committed %X", height, got, want)
	}
	return record.EncodeBlock(block, response), nil
}
