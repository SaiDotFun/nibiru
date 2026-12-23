//go:build pebbledb

package difftest

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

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
			if err = m.importAgain(switchAt - 1); err == nil {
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

// followIAVL runs blocks below switchAt on IAVL and keeps the copy near them.
func (m *machine) followIAVL(until int64, committed func(int64)) error {
	node, err := iavlBackend.Open(m.iavl, m.model)
	if err != nil {
		return err
	}
	defer node.Close()
	last := node.MS.LastCommitID()
	err = m.journal.Recover(last, multi.NewStore(m.copy.DB(), nil).LastCommitID().Version)
	if errors.Is(err, journal.ErrGap) {
		if last.Version < switchImport {
			err = m.journal.Reset()
		} else {
			err = m.importAgain(last.Version)
		}
	} else if err == nil && last.Version >= switchImport {
		err = m.importOnce(last.Version)
	}
	if err != nil {
		return err
	}
	for h := node.Next(); h < switchAt && h <= until; h++ {
		parent := node.MS.LastCommitID()
		if err := m.run(node, h, committed); err != nil {
			return err
		}
		if err := m.journal.Append(m.entry(h, parent.Hash)); err != nil {
			return err
		}
		if h == switchImport {
			err = m.importOnce(h)
		} else if h > switchImport && h%2 == 0 {
			err = m.catchUp()
		}
		if err != nil {
			return err
		}
	}
	return nil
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
func (m *machine) importOnce(height int64) error {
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
	if _, err := live.Import(context.Background(), m.iavl, m.copy, live.Options{Height: height}); err != nil {
		return err
	}
	_, err = multi.Adopt(m.copy.DB(), height, time.Unix(height, 0).UTC())
	return err
}

// importAgain replaces a copy that missed a block.
func (m *machine) importAgain(height int64) error {
	*m.reimports++
	if err := m.copy.DB().DeleteRange([]byte{0}, []byte{0xFF}, pebble.Sync); err != nil {
		return err
	}
	if err := m.journal.Reset(); err != nil {
		return err
	}
	return m.importOnce(height)
}

// withCopy loads the flat copy.
func (m *machine) withCopy(use func(flatswitch.Copy) error) error {
	node, err := flatBackend.Open(m.copy, m.model)
	if err != nil {
		return err
	}
	defer node.Close()
	imported, err := live.Completed(m.copy)
	if err != nil {
		return err
	}
	if imported == nil {
		return fmt.Errorf("%w: no finished import", flatswitch.ErrNotReady)
	}
	c := flatswitch.Copy{
		DB: m.copy.DB(), Store: node.MS.(*multi.Store), Journal: m.journal,
		Imported: types.CommitID{Version: imported.Height, Hash: imported.AppHash},
	}
	for _, key := range node.keys {
		c.Keys = append(c.Keys, key)
	}
	return use(c)
}

func (m *machine) catchUp() error {
	return m.withCopy(func(c flatswitch.Copy) error {
		_, err := journal.NewReplayer(c.Journal, c.Store, c.Keys, c.Imported).CatchUp(context.Background())
		return err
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
// flat copy follows it, switches, and goes on. IAVL, journal and copy share the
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
				sides, reimports := map[flatswitch.Side]int{}, 0

				for n, crashed := 1, true; crashed; n++ {
					rng := rand.New(rand.NewSource(seed<<32 + int64(n)))
					fs := newFS(t)
					m := &machine{model: model, want: want, reimports: &reimports}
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
				t.Logf("restarted on IAVL %d, before the switch %d, on flat %d; copies replaced %d",
					sides[flatswitch.IAVL], sides[flatswitch.Pending], sides[flatswitch.Flat], reimports)
				for _, side := range []flatswitch.Side{flatswitch.IAVL, flatswitch.Pending, flatswitch.Flat} {
					require.NotZero(t, sides[side], "side %d", side)
				}
				require.NotZero(t, reimports)
			})
		}
	}
}
