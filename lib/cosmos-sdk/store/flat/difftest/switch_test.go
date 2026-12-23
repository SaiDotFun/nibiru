//go:build pebbledb

package difftest

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

const (
	switchImport = 3
	switchAt     = 9 // the first flat block
)

// machine is one disk with the IAVL database, the journal and the flat copy.
type machine struct {
	model *Model
	want  [][]byte // app hash of each height: IAVL below switchAt, then flat

	iavl, copy *dbm.PebbleDB
	journal    *journal.Journal
	reimports  *int
	overlap    *int // blocks committed while an import ran
}

func (m *machine) open(fs *CrashFS) (err error) {
	if m.iavl, err = openPebble(fs); err != nil {
		return err
	}
	if m.copy, err = openPebbleNamed(fs, "flat"); err != nil {
		return err
	}
	m.journal, err = journal.Open("/data/journal", &pebble.Options{FS: fs, Logger: quietLogger{}})
	return err
}

func (m *machine) close() error {
	return errors.Join(m.journal.Close(), m.copy.Close(), m.iavl.Close())
}

func (m *machine) side() (flatswitch.Side, error) {
	recorded, err := flatswitch.Recorded(m.copy.DB())
	if err != nil {
		return 0, err
	}
	return flatswitch.Choose(recorded, switchAt, iavlBackend.New(m.iavl).LastCommitID().Version)
}

// start runs the node from whatever is on disk up to the given height, and
// calls committed after each block.
func (m *machine) start(until int64, committed func(int64)) error {
	side, err := m.side()
	if err != nil {
		return err
	}
	if side == flatswitch.IAVL {
		if err := m.followIAVL(until, committed); err != nil {
			return fmt.Errorf("on IAVL: %w", err)
		}
		if until < switchAt {
			return nil
		}
		side = flatswitch.Pending
	}
	if side == flatswitch.Pending {
		err := m.finish()
		if errors.Is(err, flatswitch.ErrNotReady) {
			if err = m.discardCopy(); err == nil {
				err = m.importOnce(context.Background(), switchAt-1, nil)
			}
			if err == nil {
				err = m.finish()
			}
		}
		if err != nil {
			return fmt.Errorf("switch: %w", err)
		}
	}
	node, err := flatBackend.Open(m.copy, m.model)
	if err != nil {
		return err
	}
	defer node.Close()
	return m.run(node, until, committed)
}

func (m *machine) run(node *Node, until int64, committed func(int64)) error {
	for h := node.Next(); h <= until; h++ {
		hash, err := node.RunBlock(nil)
		if err != nil {
			return err
		}
		if !bytes.Equal(hash, m.want[h-1]) {
			return fmt.Errorf("height %d: app hash %x, want %x", h, hash, m.want[h-1])
		}
		committed(h)
	}
	return nil
}

// followIAVL runs blocks below switchAt on IAVL while another goroutine imports
// the copy and then keeps it near them.
func (m *machine) followIAVL(until int64, committed func(int64)) error {
	node, err := iavlBackend.Open(m.iavl, m.model)
	if err != nil {
		return err
	}
	defer node.Close()
	last := node.MS.LastCommitID()
	importedAt, err := m.importedAt()
	if err != nil {
		return err
	}
	err = m.journal.Recover(last, importedAt, multi.NewStore(m.copy.DB(), nil).LastCommitID().Version)
	if errors.Is(err, journal.ErrGap) {
		err = m.discardCopy()
	}
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	var follower errgroup.Group
	imported := make(chan struct{})
	// Each subtree that the import finishes waits for one more block, so that the
	// two overlap however small the state is.
	blocks := make(chan struct{}, switchAt)
	release := sync.OnceFunc(func() { close(blocks) })
	follow := func(height int64) {
		follower.Go(func() error {
			err := m.importOnce(ctx, height, func(live.Progress) { <-blocks })
			close(imported)
			if err != nil {
				return err
			}
			return m.follow(ctx)
		})
	}
	if last.Version >= switchImport {
		follow(last.Version)
	}
	err = func() error {
		defer release()
		for h := node.Next(); h < switchAt && h <= until; h++ {
			// Leave the last blocks to a copy that has finished its import.
			if h == switchAt-2 {
				release()
				<-imported
			}
			parent := node.MS.LastCommitID()
			if err := m.run(node, h, committed); err != nil {
				return err
			}
			if err := m.journal.Append(m.entry(h, parent.Hash)); err != nil {
				return err
			}
			if h == switchImport {
				follow(h)
			} else if h > switchImport {
				select {
				case <-imported:
				default:
					*m.overlap++
				}
				if h < switchAt-2 {
					blocks <- struct{}{}
				}
			}
		}
		return nil
	}()
	cancel()
	if followErr := follower.Wait(); !errors.Is(followErr, context.Canceled) {
		err = errors.Join(err, followErr)
	}
	return err
}

// entry is what a node records about a block: the last write to each key.
func (m *machine) entry(height int64, parentHash []byte) journal.Entry {
	blockHash := func(h int64) []byte { return binary.BigEndian.AppendUint64(make([]byte, 24), uint64(h)) }
	e := journal.Entry{
		Header: cmtproto.Header{
			Height: height, Time: time.Unix(height, 0).UTC(), AppHash: parentHash,
			LastBlockId: cmtproto.BlockID{Hash: blockHash(height - 1)},
		},
		BlockHash: blockHash(height),
		Root:      m.want[height-1],
	}
	last := map[string]map[string]flat.Value{}
	for _, tx := range m.model.Block(height).Txs {
		if tx.Revert {
			continue
		}
		for _, op := range tx.Ops {
			if last[op.Store] == nil {
				last[op.Store] = map[string]flat.Value{}
			}
			last[op.Store][string(op.Key)] = flat.Value{Present: !op.Delete, Bytes: op.Value}
		}
	}
	for _, name := range m.model.At(height).StoreNames() {
		writes := journal.StoreWrites{Store: name}
		for _, key := range sortedKeys(last[name]) {
			writes.Writes = append(writes.Writes, journal.Write{Key: key, New: last[name][string(key)]})
		}
		e.Stores = append(e.Stores, writes)
	}
	return e
}

// importOnce imports and adopts IAVL's state unless the copy already has a
// commit. An interrupted import continues at the height it started with.
func (m *machine) importOnce(ctx context.Context, height int64, progress func(live.Progress)) error {
	if multi.NewStore(m.copy.DB(), nil).LastCommitID().Version != 0 {
		return nil
	}
	started, err := m.copy.Get(multi.SourceKey())
	if err != nil {
		return err
	}
	if started != nil {
		var info types.CommitInfo
		if err := info.Unmarshal(started); err != nil {
			return err
		}
		height = info.Version
	}
	if _, err := live.Import(ctx, m.iavl, m.copy, live.Options{Height: height, Progress: progress}); err != nil {
		return err
	}
	_, err = multi.Adopt(m.copy.DB(), height, time.Unix(height, 0).UTC())
	return err
}

// discardCopy drops a copy that missed a block, and the journal with it.
func (m *machine) discardCopy() error {
	*m.reimports++
	if err := m.copy.DB().DeleteRange([]byte{0}, []byte{0xFF}, pebble.Sync); err != nil {
		return err
	}
	return m.journal.Reset()
}

// importedAt returns IAVL's commit that the copy was imported from, or zero
// while no import has finished.
func (m *machine) importedAt() (types.CommitID, error) {
	done, err := live.Completed(m.copy)
	if err != nil || done == nil {
		return types.CommitID{}, err
	}
	return types.CommitID{Version: done.Height, Hash: done.AppHash}, nil
}

// withCopy loads the flat copy.
func (m *machine) withCopy(use func(flatswitch.Copy) error) error {
	node, err := flatBackend.Open(m.copy, m.model)
	if err != nil {
		return err
	}
	defer node.Close()
	imported, err := m.importedAt()
	if err != nil {
		return err
	}
	if imported.Version == 0 {
		return fmt.Errorf("%w: no finished import", flatswitch.ErrNotReady)
	}
	c := flatswitch.Copy{
		DB: m.copy.DB(), Store: node.MS.(*multi.Store), Journal: m.journal,
		Imported: imported,
	}
	for _, key := range node.keys {
		c.Keys = append(c.Keys, key)
	}
	return use(c)
}

func (m *machine) follow(ctx context.Context) error {
	return m.withCopy(func(c flatswitch.Copy) error {
		return journal.NewReplayer(c.Journal, c.Store, c.Keys, c.Imported).Follow(ctx)
	})
}

func (m *machine) finish() error {
	source, err := iavlBackend.Open(m.iavl, m.model)
	if err != nil {
		return err
	}
	defer source.Close()
	if multi.NewStore(m.copy.DB(), nil).LastCommitID().Version == 0 {
		return fmt.Errorf("%w: the copy has no commit", flatswitch.ErrNotReady)
	}
	return m.withCopy(func(c flatswitch.Copy) error {
		c.Check = func(ctx context.Context, height int64) error {
			_, err := live.Compare(ctx, m.iavl, c.DB, height, live.CompareOptions{})
			return err
		}
		return flatswitch.Finish(context.Background(), c, source.MS, switchAt)
	})
}

// check compares what a restarted node reports with acked, the last height
// whose Commit had returned, or the one after it.
func (m *machine) check(acked int64, rng *rand.Rand) (flatswitch.Side, error) {
	side, err := m.side()
	if err != nil {
		return 0, err
	}
	backend, db := iavlBackend, m.iavl
	if side == flatswitch.Flat {
		backend, db = flatBackend, m.copy
	}
	node, err := backend.Open(db, m.model)
	if err != nil {
		return side, err
	}
	defer node.Close()
	id := node.MS.LastCommitID()
	if id.Version != acked && id.Version != acked+1 {
		return side, fmt.Errorf("side %d is at height %d after Commit returned for %d", side, id.Version, acked)
	}
	if !bytes.Equal(id.Hash, m.want[id.Version-1]) {
		return side, fmt.Errorf("side %d reports %x at height %d, want %x", side, id.Hash, id.Version, m.want[id.Version-1])
	}
	return side, node.CheckTip(rng)
}

// TestSwitchCrash loses power at each sync of a node that runs on IAVL while a
// flat copy is imported and follows it, switches, and goes on. IAVL, journal and copy share the
// disk. The node must come back on one side with that side's app hash, then
// finish with the state of a node that lost no power.
func TestSwitchCrash(t *testing.T) {
	for seed := int64(0); seed < 2; seed++ {
		for _, torn := range []bool{false, true} {
			t.Run(fmt.Sprintf("seed%d_torn%t", seed, torn), func(t *testing.T) {
				t.Parallel()
				model := NewModel(Generate(seed, Config{Blocks: switchAt + 2, Stores: 3}))
				onIAVL, _ := newCrashRun(t, iavlBackend, model)
				onFlat, _ := newCrashRun(t, flatBackend, model)
				want := append(append([][]byte{}, onIAVL.hashes[:switchAt-1]...), onFlat.hashes[switchAt-1:]...)
				sides, runs, reimports, overlap := map[flatswitch.Side]int{}, 0, 0, 0

				for n, crashed := 1, true; crashed; n++ {
					runs++
					rng := rand.New(rand.NewSource(seed<<32 + int64(n)))
					fs := newFS(t)
					m := &machine{model: model, want: want, reimports: &reimports, overlap: &overlap}
					require.NoError(t, m.open(fs))
					require.NoError(t, m.start(1, func(int64) {}))
					require.NoError(t, m.close())

					var last, acked atomic.Int64
					last.Store(1)
					fs.CrashAt(n, func() { acked.Store(last.Load()) })
					require.NoError(t, m.open(fs), "sync %d", n)
					require.NoError(t, m.start(model.Tip(), last.Store), "sync %d", n)
					require.NoError(t, m.close())
					var tear *rand.Rand
					if torn {
						tear = rng
					}
					var err error
					crashed, err = fs.Restart(tear)
					require.NoError(t, err)
					if !crashed {
						acked.Store(last.Load())
					}

					require.NoError(t, m.open(fs), "sync %d", n)
					side, err := m.check(acked.Load(), rng)
					require.NoError(t, err, "sync %d", n)
					sides[side]++
					require.NoError(t, m.start(model.Tip(), func(int64) {}), "sync %d", n)
					side, err = m.check(model.Tip(), rng)
					require.NoError(t, err, "sync %d", n)
					require.Equal(t, flatswitch.Flat, side)
					node, err := flatBackend.Open(m.copy, model)
					require.NoError(t, err)
					require.NoError(t, node.CheckHistory(switchAt-1, rng), "sync %d", n)
					require.NoError(t, node.Close())
					require.NoError(t, m.close())
				}
				t.Logf("restarted on IAVL %d, before the switch %d, on flat %d; copies replaced %d, blocks during an import %d",
					sides[flatswitch.IAVL], sides[flatswitch.Pending], sides[flatswitch.Flat], reimports, overlap)
				for _, side := range []flatswitch.Side{flatswitch.IAVL, flatswitch.Pending, flatswitch.Flat} {
					require.NotZero(t, sides[side], "side %d", side)
				}
				require.NotZero(t, reimports)
				require.GreaterOrEqual(t, overlap, 2*runs)
			})
		}
	}
}
