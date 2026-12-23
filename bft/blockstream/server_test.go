package blockstream

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// never makes the periodic check too rare to matter.
const never = time.Hour

// chain commits blocks to real stores, in the order consensus does.
type chain struct {
	t      testing.TB
	blocks *store.BlockStore
	states sm.Store
	state  sm.State
	commit *types.Commit
	txSize int
	path   string
}

func newChain(t testing.TB, count int) *chain {
	key := ed25519.GenPrivKeyFromSecret([]byte("validator")).PubKey()
	state, err := sm.MakeGenesisState(&types.GenesisDoc{
		ChainID: "test-1", GenesisTime: time.Unix(1_700_000_000, 0).UTC(),
		Validators: []types.GenesisValidator{{PubKey: key, Power: 1}},
	})
	require.NoError(t, err)
	// Test names can exceed the length limit of a socket path.
	dir, err := os.MkdirTemp("", "bs")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	c := &chain{
		t: t, blocks: store.NewBlockStore(dbm.NewMemDB()),
		states: sm.NewStore(dbm.NewMemDB(), sm.StoreOptions{}),
		state:  state, commit: &types.Commit{}, txSize: 10, path: filepath.Join(dir, "s"),
	}
	require.NoError(t, c.states.Save(state))
	c.grow(count)
	return c
}

// save stores the next block and its results without committing the state.
func (c *chain) save(change func(*abci.ResponseFinalizeBlock)) sm.State {
	s := c.state
	height := s.LastBlockHeight + 1
	tx := make(types.Tx, c.txSize)
	copy(tx, fmt.Sprint("tx", height))
	at := s.LastBlockTime.Add(time.Second)
	block := types.MakeBlock(height, []types.Tx{tx}, c.commit, nil)
	block.Populate(s.Version.Consensus, s.ChainID, at, s.LastBlockID, s.Validators.Hash(),
		s.NextValidators.Hash(), s.ConsensusParams.Hash(), s.AppHash, s.LastResultsHash,
		s.Validators.Validators[0].Address)
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(c.t, err)
	id := types.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
	c.commit = &types.Commit{Height: height, BlockID: id, Signatures: []types.CommitSig{{
		BlockIDFlag: types.BlockIDFlagCommit, ValidatorAddress: s.Validators.Validators[0].Address,
		Timestamp: at, Signature: make([]byte, 64),
	}}}
	c.blocks.SaveBlock(block, parts, c.commit)
	response := &abci.ResponseFinalizeBlock{
		AppHash: []byte{1}, TxResults: []*abci.ExecTxResult{{GasUsed: height}},
	}
	s.LastResultsHash = sm.TxResultsHash(response.TxResults)
	if change != nil {
		change(response)
	}
	require.NoError(c.t, c.states.SaveFinalizeBlockResponse(height, response))
	s.LastBlockHeight, s.LastBlockID, s.LastBlockTime = height, id, at
	s.LastValidators, s.AppHash = s.Validators, response.AppHash
	return s
}

func (c *chain) grow(count int) {
	for range count {
		c.state = c.save(nil)
		require.NoError(c.t, c.states.Save(c.state))
	}
}

func (c *chain) serve(interval time.Duration) *Server {
	s, err := start(c.path, c.states, c.blocks, record, log.NewNopLogger(), interval, helloTimeout)
	require.NoError(c.t, err)
	c.t.Cleanup(s.Stop)
	return s
}

// record is enough to tell which block and which results were sent.
func record(block *types.Block, response *abci.ResponseFinalizeBlock) []byte {
	out := fmt.Appendf(nil, "%d %X %d ", block.Height, block.Hash(), response.TxResults[0].GasUsed)
	return append(out, block.Txs[0]...)
}

type client struct {
	t testing.TB
	net.Conn
	in *bufio.Reader
}

func (c *chain) dial() client {
	conn, err := net.Dial("unix", c.path)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { conn.Close() })
	require.NoError(c.t, conn.SetDeadline(time.Now().Add(20*time.Second)))
	return client{c.t, conn, bufio.NewReader(conn)}
}

func (c client) next() (byte, []byte) {
	c.t.Helper()
	head := make([]byte, 5)
	_, err := io.ReadFull(c.in, head)
	require.NoError(c.t, err)
	payload := make([]byte, binary.BigEndian.Uint32(head[1:]))
	_, err = io.ReadFull(c.in, payload)
	require.NoError(c.t, err)
	return head[0], payload
}

func (c client) latest(want int64) {
	c.t.Helper()
	kind, payload := c.next()
	require.Equal(c.t, "L", string(kind))
	require.Equal(c.t, want, int64(binary.BigEndian.Uint64(payload)))
}

func (c client) hello(chainID string, height int64, hash string) {
	c.t.Helper()
	_, err := fmt.Fprintf(c, "%s %d %s\n", chainID, height, hash)
	require.NoError(c.t, err)
}

func (c client) blocks(source *chain, from, to int64) {
	c.t.Helper()
	for height := from; height <= to; {
		kind, payload := c.next()
		if kind == 'L' {
			continue
		}
		require.Equal(c.t, "B", string(kind), "%s", payload)
		response, err := source.states.LoadFinalizeBlockResponse(height)
		require.NoError(c.t, err)
		require.Equal(c.t, record(source.blocks.LoadBlock(height), response), payload)
		height++
	}
}

func (c client) ends(kind string, payload string) {
	c.t.Helper()
	gotKind, got := c.next()
	require.Equal(c.t, kind, string(gotKind), "%s", got)
	require.Contains(c.t, string(got), payload)
	_, err := c.in.ReadByte()
	require.ErrorIs(c.t, err, io.EOF)
}

func (c *chain) hash(height int64) string {
	return c.blocks.LoadBlockMeta(height).BlockID.Hash.String()
}

func height(h int64) string { return string(binary.BigEndian.AppendUint64(nil, uint64(h))) }

func TestCatchesUpThenFollowsWakeups(t *testing.T) {
	c := newChain(t, 5)
	s := c.serve(never)
	reader := c.dial()
	reader.latest(5)
	reader.hello("test-1", 2, c.hash(2))
	reader.blocks(c, 3, 5)
	for h := int64(6); h < 30; h++ {
		c.grow(1)
		s.Wake()
		reader.latest(h)
		reader.blocks(c, h, h)
	}
	// A client at the head gets only what comes next.
	idle := c.dial()
	idle.latest(29)
	idle.hello("test-1", 29, c.hash(29))
	c.grow(3)
	s.Wake()
	idle.latest(32)
	idle.blocks(c, 30, 32)
}

func TestStartsAtGenesis(t *testing.T) {
	c := newChain(t, 0)
	s := c.serve(never)
	reader := c.dial()
	reader.latest(0)
	reader.hello("test-1", 0, "-")
	c.grow(1)
	s.Wake()
	reader.latest(1)
	reader.blocks(c, 1, 1)
}

func TestRecoversLostWakeup(t *testing.T) {
	c := newChain(t, 1)
	c.serve(20 * time.Millisecond)
	reader := c.dial()
	reader.latest(1)
	reader.hello("test-1", 1, c.hash(1))
	c.grow(2) // Nothing calls Wake, and no later block follows.
	reader.blocks(c, 2, 3)
}

func TestSendsOnlyCommittedBlocks(t *testing.T) {
	c := newChain(t, 2)
	s := c.serve(time.Millisecond)
	reader := c.dial()
	reader.latest(2)
	reader.hello("test-1", 1, c.hash(1))
	reader.blocks(c, 2, 2)
	saved := c.save(nil)
	require.EqualValues(t, 3, c.blocks.Height())
	s.Wake()
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	_, err := reader.in.ReadByte()
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(20*time.Second)))
	require.NoError(t, c.states.Save(saved))
	s.Wake()
	reader.latest(3)
	reader.blocks(c, 3, 3)
}

func TestKilledReaderResumes(t *testing.T) {
	c := newChain(t, 200)
	c.txSize = 10_000
	c.grow(100)
	s := c.serve(never)
	from := int64(1)
	for from < 300 {
		reader := c.dial()
		reader.latest(300)
		hash := "-"
		if from > 1 {
			hash = c.hash(from - 1)
		}
		reader.hello("test-1", from-1, hash)
		to := min(from+70, 300)
		reader.blocks(c, from, to)
		// The server is still sending when the client goes away.
		require.NoError(t, reader.Close())
		from = to + 1
	}
	c.grow(1)
	s.Wake()
	reader := c.dial()
	reader.hello("test-1", 300, c.hash(300))
	reader.blocks(c, 301, 301)
}

func TestStalledReaderCostsNothing(t *testing.T) {
	c := newChain(t, 1)
	c.txSize = 100_000
	s := c.serve(never)
	stalled := c.dial()
	stalled.latest(1)
	stalled.hello("test-1", 0, "-")
	stalled.blocks(c, 1, 1)
	other := c.dial()
	other.latest(1)
	other.hello("test-1", 0, "-")
	other.blocks(c, 1, 1) // Both are served now, so the count below is steady.

	const count = 300 // 30 MB of transactions, far above any socket buffer.
	goroutines := runtime.NumGoroutine()
	var wakes []time.Duration
	for range count {
		c.grow(1)
		begin := time.Now()
		s.Wake()
		wakes = append(wakes, time.Since(begin))
	}
	require.LessOrEqual(t, runtime.NumGoroutine(), goroutines)
	slices.Sort(wakes)
	t.Logf("Wake with a stalled reader: median %v, slowest %v", wakes[count/2], wakes[count-1])
	require.Less(t, wakes[count/2], time.Millisecond)

	other.blocks(c, 2, count+1)
	stalled.blocks(c, 2, count+1)
}

func TestReportsPrunedHeights(t *testing.T) {
	c := newChain(t, 20)
	_, evidence, err := c.blocks.PruneBlocks(10, c.state)
	require.NoError(t, err)
	require.NoError(t, c.states.PruneStates(1, 10, evidence))
	c.serve(never)

	reader := c.dial()
	reader.latest(20)
	reader.hello("test-1", 4, "-")
	reader.ends("P", height(10))

	// The client's own block is gone, and the next one still names its hash.
	hash := c.blocks.LoadBlock(10).LastBlockID.Hash.String()
	reader = c.dial()
	reader.latest(20)
	reader.hello("test-1", 9, hash)
	reader.blocks(c, 10, 20)
}

func TestReportsPruningThatOvertakesAReader(t *testing.T) {
	c := newChain(t, 1)
	c.txSize = 100_000
	c.grow(100)
	c.serve(never)
	reader := c.dial()
	reader.latest(101)
	reader.hello("test-1", 0, "-")
	kind, _ := reader.next()
	require.Equal(t, "B", string(kind))
	_, evidence, err := c.blocks.PruneBlocks(100, c.state)
	require.NoError(t, err)
	require.NoError(t, c.states.PruneStates(1, 100, evidence))
	for kind == 'B' {
		var payload []byte
		if kind, payload = reader.next(); kind != 'B' {
			require.Equal(t, "P", string(kind), "%s", payload)
			require.Equal(t, height(100), string(payload))
		}
	}
}

func TestRefusesClientsItCannotContinue(t *testing.T) {
	c := newChain(t, 5)
	c.serve(never)
	for _, test := range []struct {
		chainID    string
		height     int64
		hash       string
		kind, tell string
	}{
		{"test-1", 3, c.hash(2), "C", height(3)},
		{"test-1", 5, c.hash(4), "C", height(5)},
		{"other-1", 3, c.hash(3), "E", `runs chain "test-1"`},
		{"test-1", 6, "-", "E", "above the committed height 5"},
		{"test-1", -1, "-", "E", "is not a chain ID"},
		{"test-1", 3, "xyz", "E", "block hash"},
	} {
		reader := c.dial()
		reader.latest(5)
		reader.hello(test.chainID, test.height, test.hash)
		reader.ends(test.kind, test.tell)
	}
}

func TestRefusesResultsTheChainDidNotCommit(t *testing.T) {
	c := newChain(t, 2)
	c.state = c.save(func(r *abci.ResponseFinalizeBlock) { r.TxResults[0].GasUsed++ })
	require.NoError(t, c.states.Save(c.state))
	s := c.serve(never)
	for range 2 { // Checked against the state first, then the next header.
		reader := c.dial()
		reader.hello("test-1", 1, c.hash(1))
		reader.blocks(c, 2, 2)
		reader.ends("E", "results at height 3")
		c.grow(1)
		s.Wake()
		require.Eventually(t, func() bool { return s.current().height == 4 }, time.Second, time.Millisecond)
	}
}

func TestLimitsClients(t *testing.T) {
	c := newChain(t, 1)
	s := c.serve(never)
	var open []client
	for range maxClients {
		reader := c.dial()
		reader.latest(1)
		reader.hello("test-1", 0, "-")
		reader.blocks(c, 1, 1)
		open = append(open, reader)
	}
	_, err := c.dial().in.ReadByte()
	require.Error(t, err)
	// One that leaves makes room at once, without a new block.
	require.NoError(t, open[0].Close())
	require.Eventually(t, func() bool {
		b, err := c.dial().in.ReadByte()
		return err == nil && b == 'L'
	}, 5*time.Second, 10*time.Millisecond)
	c.grow(1)
	s.Wake()
	open[1].latest(2)
	open[1].blocks(c, 2, 2)
}

func TestClosesAClientThatNeverSaysHello(t *testing.T) {
	c := newChain(t, 1)
	s, err := start(c.path, c.states, c.blocks, record, log.NewNopLogger(), never, 50*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(s.Stop)
	reader := c.dial()
	reader.latest(1)
	reader.hello("test-1", 1, c.hash(1))
	silent := c.dial()
	silent.latest(1)
	_, err = silent.in.ReadByte()
	require.ErrorIs(t, err, io.EOF)
	// The deadline does not apply to a client that said hello.
	c.grow(1)
	s.Wake()
	reader.latest(2)
	reader.blocks(c, 2, 2)
}

// brokenStates panics once it is told to.
type brokenStates struct {
	sm.Store
	broken atomic.Bool
}

func (s *brokenStates) Load() (sm.State, error) {
	if s.broken.Load() {
		panic("broken state store")
	}
	return s.Store.Load()
}

func TestPanicEndsOnlyTheStream(t *testing.T) {
	c := newChain(t, 1)
	states := &brokenStates{Store: c.states}
	s, err := start(c.path, states, c.blocks, record, log.NewNopLogger(), never, helloTimeout)
	require.NoError(t, err)
	reader := c.dial()
	reader.latest(1)
	reader.hello("test-1", 1, c.hash(1))
	states.broken.Store(true)
	s.Wake()
	_, err = reader.in.ReadByte()
	require.Error(t, err)
	_, err = net.Dial("unix", c.path)
	require.Error(t, err)
	s.Wake() // The node goes on calling it.
	s.Stop()
}

func TestStopDisconnectsClientsAndRestartReplacesTheSocket(t *testing.T) {
	c := newChain(t, 1)
	c.txSize = 100_000
	c.grow(100)
	s, err := Start(c.path, c.states, c.blocks, record, log.NewNopLogger())
	require.NoError(t, err)
	info, err := os.Stat(c.path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	c.dial() // Never says hello.
	idle, stalled := c.dial(), c.dial()
	idle.hello("test-1", 101, c.hash(101))
	stalled.hello("test-1", 0, "-")
	time.Sleep(20 * time.Millisecond)
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
	idle.latest(101)
	_, err = idle.in.ReadByte()
	require.Error(t, err)

	// A killed node does not remove its socket.
	left, err := net.ListenUnix("unix", &net.UnixAddr{Name: c.path, Net: "unix"})
	require.NoError(t, err)
	left.SetUnlinkOnClose(false)
	require.NoError(t, left.Close())
	c.serve(never)
	reader := c.dial()
	reader.latest(101)
}
