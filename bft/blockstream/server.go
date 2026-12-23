// Package blockstream sends committed blocks and their results to local
// processes over a Unix socket.
//
// It runs beside consensus and only reads the block and state stores. The
// node's one call into it, Wake, never blocks.
//
// The server speaks first. Every frame is a type byte, a big-endian uint32
// length and the payload:
//
//	'L'  the highest committed height, a big-endian uint64
//	'B'  one block in the encoding of search/crates/codec
//	'P'  the stores no longer have the next block; the payload is the lowest
//	     height that may still be there, a big-endian uint64
//	'C'  the block at the client's height has another hash; the payload is that
//	     height, a big-endian uint64
//	'E'  any other failure, as text
//
// After the first 'L' the client sends one line, "CHAIN_ID HEIGHT HASH\n", with
// the last block it has. HASH is hex, or "-" to skip the check. The server then
// sends every later block in order and follows the chain. It sends 'L' before
// the blocks it announces, and closes the connection after 'P', 'C' or 'E'.
package blockstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	// checkInterval bounds the delay when a wakeup is lost, or never sent, as
	// during block sync.
	checkInterval = time.Second
	maxHello      = 1 << 10
	// helloTimeout and maxClients bound the file descriptors in use, which the
	// node shares with its peers and databases.
	helloTimeout = 30 * time.Second
	maxClients   = 16
)

type States interface {
	Load() (sm.State, error)
	LoadFinalizeBlockResponse(height int64) (*abci.ResponseFinalizeBlock, error)
}

type Blocks interface {
	Base() int64
	ReadBlock(height int64) (*types.Block, error)
}

// Encoder turns a block and its results into the payload of a 'B' frame.
type Encoder func(*types.Block, *abci.ResponseFinalizeBlock) []byte

type Server struct {
	states States
	blocks Blocks
	encode Encoder
	logger log.Logger

	listener net.Listener
	wake     chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	tasks    sync.WaitGroup
	// clients holds one entry for each open connection.
	clients chan struct{}
	hello   time.Duration

	mu   sync.Mutex
	head head
}

// head is the last block whose state is saved. A block store can hold one more
// block, which is not committed yet.
type head struct {
	chainID       string
	height        int64
	hash, results []byte
	// moved is closed when a later head replaces this one.
	moved chan struct{}
}

// Start listens on a Unix socket that only the node's user can open. Stop the
// server before closing the stores.
func Start(path string, states States, blocks Blocks, encode Encoder, logger log.Logger) (*Server, error) {
	return start(path, states, blocks, encode, logger, checkInterval, helloTimeout)
}

func start(path string, states States, blocks Blocks, encode Encoder, logger log.Logger, interval, hello time.Duration) (*Server, error) {
	s := &Server{
		states: states, blocks: blocks, encode: encode, logger: logger,
		wake: make(chan struct{}, 1), clients: make(chan struct{}, maxClients), hello: hello,
		head: head{moved: make(chan struct{})},
	}
	if err := s.refresh(); err != nil {
		return nil, err
	}
	// A killed node leaves its socket behind.
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	s.listener = listener
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.tasks.Go(func() { s.follow(interval) })
	s.tasks.Go(s.accept)
	return s, nil
}

// Wake says that a block was committed. It never blocks: one pending wakeup
// covers every block saved before the server reads the state.
func (s *Server) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Stop disconnects every client and waits until nothing reads the stores.
func (s *Server) Stop() {
	s.end()
	s.tasks.Wait()
}

func (s *Server) end() {
	s.cancel()
	if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		s.logger.Error("Closing block stream", "err", err)
	}
}

func (s *Server) follow(interval time.Duration) {
	// Without this loop no client would hear of new blocks.
	defer s.end()
	defer s.logPanic()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
		if err := s.refresh(); err != nil {
			s.logger.Error("Reading committed state for the block stream", "err", err)
		}
	}
}

// logPanic is deferred wherever the server runs, because the node must outlive
// a bug here.
func (s *Server) logPanic() {
	if r := recover(); r != nil {
		s.logger.Error("Block stream panicked", "err", r)
	}
}

func (s *Server) refresh() error {
	state, err := s.states.Load()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if state.LastBlockHeight <= s.head.height && s.head.chainID != "" {
		return nil
	}
	close(s.head.moved)
	s.head = head{
		chainID: state.ChainID, height: state.LastBlockHeight,
		hash: state.LastBlockID.Hash, results: state.LastResultsHash,
		moved: make(chan struct{}),
	}
	return nil
}

func (s *Server) current() head {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.head
}

func (s *Server) accept() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			s.logger.Error("Accepting a block stream client", "err", err)
			// Running out of file descriptors must not spin.
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		select {
		case s.clients <- struct{}{}:
			s.tasks.Go(func() {
				defer func() { <-s.clients }()
				s.serve(conn)
			})
		default:
			s.logger.Error("Refusing a block stream client", "limit", maxClients)
			conn.Close()
		}
	}
}

// failure is what the client is told before the connection closes.
type failure struct {
	kind   byte
	height int64
}

func (f failure) Error() string {
	if f.kind == 'P' {
		return fmt.Sprintf("the stores start at height %d", f.height)
	}
	return fmt.Sprintf("the client has another block at height %d", f.height)
}

func (s *Server) serve(conn net.Conn) {
	defer conn.Close()
	// Unblocks a write to a client that stopped reading.
	ctx, leave := context.WithCancel(s.ctx)
	defer leave()
	context.AfterFunc(ctx, func() { conn.Close() })
	defer s.logPanic()
	if err := conn.SetReadDeadline(time.Now().Add(s.hello)); err != nil {
		return
	}

	out := bufio.NewWriterSize(conn, 1<<16)
	err := s.stream(ctx, leave, conn, out)
	var netErr net.Error
	if ctx.Err() != nil || errors.Is(err, io.EOF) || errors.As(err, &netErr) {
		return // The client left, or the node is stopping.
	}
	s.logger.Error("Block stream ended", "err", err)
	var told failure
	if errors.As(err, &told) {
		err = writeHeight(out, told.kind, told.height)
	} else {
		err = writeFrame(out, 'E', []byte(err.Error()))
	}
	if err == nil {
		_ = out.Flush()
	}
}

// stream returns only when it fails.
func (s *Server) stream(ctx context.Context, leave func(), conn net.Conn, out *bufio.Writer) error {
	head := s.current()
	if err := writeHeight(out, 'L', head.height); err != nil {
		return err
	}
	if err := out.Flush(); err != nil {
		return err
	}
	announced := head.height

	chainID, last, hash, err := readHello(conn)
	if err != nil {
		return err
	}
	// Clients send nothing more, so the next read ends when this one leaves. It
	// gives up its place at once, also when no block follows.
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return err
	}
	s.tasks.Go(func() {
		defer leave()
		_, _ = io.Copy(io.Discard, conn)
	})
	head = s.current()
	if chainID != head.chainID {
		return fmt.Errorf("this node runs chain %q, not %q", head.chainID, chainID)
	}
	if last > head.height {
		return fmt.Errorf("the client is at height %d, above the committed height %d", last, head.height)
	}
	next := last + 1
	var block *types.Block // The one at next, once it is read.
	parent := head.hash
	if next <= head.height {
		if block, err = s.read(next); err != nil {
			return err
		}
		parent = block.LastBlockID.Hash
	}
	if hash != nil && !bytes.Equal(hash, parent) {
		return failure{'C', last}
	}

	for {
		if head.height > announced {
			if err := writeHeight(out, 'L', head.height); err != nil {
				return err
			}
			announced = head.height
		}
		for ; next <= head.height; next++ {
			var record []byte
			if record, block, err = s.record(next, block, head); err != nil {
				return err
			}
			if err := writeFrame(out, 'B', record); err != nil {
				return err
			}
		}
		if err := out.Flush(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-head.moved:
		}
		head = s.current()
	}
}

// record encodes the block at height after checking its results against the
// hash the chain committed. It returns the following block if it had to read it.
func (s *Server) record(height int64, block *types.Block, head head) (record []byte, following *types.Block, err error) {
	if block == nil {
		if block, err = s.read(height); err != nil {
			return nil, nil, err
		}
	}
	response, err := s.states.LoadFinalizeBlockResponse(height)
	var missing sm.ErrNoABCIResponsesForHeight
	if errors.As(err, &missing) {
		return nil, nil, s.pruned(height)
	}
	if err != nil {
		return nil, nil, err
	}
	want := head.results
	if height < head.height {
		if following, err = s.read(height + 1); err != nil {
			return nil, nil, err
		}
		want = following.LastResultsHash
	}
	if len(block.Txs) != len(response.TxResults) || !bytes.Equal(sm.TxResultsHash(response.TxResults), want) {
		return nil, nil, fmt.Errorf("the stored results at height %d are not the ones the chain committed", height)
	}
	return s.encode(block, response), following, nil
}

func (s *Server) read(height int64) (*types.Block, error) {
	block, err := s.blocks.ReadBlock(height)
	if err == nil && block == nil {
		err = s.pruned(height)
	}
	return block, err
}

func (s *Server) pruned(height int64) error {
	return failure{'P', max(s.blocks.Base(), height+1)}
}

func readHello(in io.Reader) (chainID string, height int64, hash []byte, err error) {
	line, err := bufio.NewReader(io.LimitReader(in, maxHello)).ReadString('\n')
	if err != nil {
		return "", 0, nil, err
	}
	var text string
	if _, err := fmt.Sscanf(line, "%s %d %s\n", &chainID, &height, &text); err != nil || height < 0 {
		return "", 0, nil, fmt.Errorf("request %q is not a chain ID, a height and a hash", line)
	}
	if text != "-" {
		if hash, err = hex.DecodeString(text); err != nil {
			return "", 0, nil, fmt.Errorf("block hash %q: %w", text, err)
		}
	}
	return chainID, height, hash, nil
}

func writeHeight(out io.Writer, kind byte, height int64) error {
	return writeFrame(out, kind, binary.BigEndian.AppendUint64(nil, uint64(height)))
}

func writeFrame(out io.Writer, kind byte, payload []byte) error {
	head := binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(payload)))
	if _, err := out.Write(head); err != nil {
		return err
	}
	_, err := out.Write(payload)
	return err
}
