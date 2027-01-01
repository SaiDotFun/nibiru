// Package capture turns the writes that a running app commits to its IAVL
// stores into journal entries, one per block.
package capture

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

var (
	// ErrStoresChanged means a chain upgrade added, renamed or deleted a store.
	// That happens while the stores load, where no listener sees it, so the
	// flat copy must be imported again.
	ErrStoresChanged = errors.New("capture: the set of persistent stores changed")
	// ErrPartialBlock means Attach was called while a block was in progress.
	ErrPartialBlock = errors.New("capture: attached in the middle of a block")
)

// source is what Capture needs from the app's store beyond CommitMultiStore.
type source interface {
	types.CommitMultiStore
	StoreKeysByName() map[string]types.StoreKey
	GetCommitInfo(version int64) (*types.CommitInfo, error)
}

// Sink receives the captured blocks. *journal.Journal is one.
type Sink interface {
	Append(journal.Entry) error
	// Fail reports that the capture stopped, so no block follows.
	Fail(error)
}

// Capture collects the final value of every key written in a block and hands
// the block to a sink once the app has committed it. A failure stops the
// capture for good and never reaches the app.
type Capture struct {
	source source
	sink   Sink
	block  sdk.RequestBeginBlock
	stores []string                         // ascending
	writes map[string]map[string]flat.Value // nil once stopped
}

var (
	_ baseapp.StreamingService = (*Capture)(nil)
	_ types.WriteListener      = (*Capture)(nil)
)

// Attach starts capturing every IAVL store of app. The sink runs inside Commit.
//
// Call it after the stores are loaded and before the app runs anything. An
// app's block state only reports its writes if the listeners were there when
// it was created: attached after InitChain, a capture misses the genesis
// writes and cannot tell.
func Attach(app *baseapp.BaseApp, sink Sink) error {
	src, ok := app.CommitMultiStore().(source)
	if !ok {
		return fmt.Errorf("capture: unsupported store %T", app.CommitMultiStore())
	}
	c := &Capture{source: src, sink: sink, stores: persistentStores(src)}
	if height := src.LastCommitID().Version; height > 0 {
		info, err := src.GetCommitInfo(height)
		if err != nil {
			return err
		}
		committed := make([]string, 0, len(info.StoreInfos))
		for _, store := range info.StoreInfos {
			// Older binaries also listed memory stores, which have no state.
			if store.CommitId.Version != 0 || len(store.CommitId.Hash) != 0 {
				committed = append(committed, store.Name)
			}
		}
		slices.Sort(committed)
		if !slices.Equal(committed, c.stores) {
			return fmt.Errorf("%w after height %d: %v became %v",
				ErrStoresChanged, height, committed, c.stores)
		}
	}
	c.clear()
	app.SetStreamingService(c)
	return nil
}

func persistentStores(src source) []string {
	var names []string
	for name, key := range src.StoreKeysByName() {
		if src.GetCommitKVStore(key).GetStoreType() == types.StoreTypeIAVL {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func (c *Capture) clear() {
	c.writes = make(map[string]map[string]flat.Value, len(c.stores))
	for _, name := range c.stores {
		c.writes[name] = map[string]flat.Value{}
	}
}

// Listeners implements baseapp.StreamingService.
func (c *Capture) Listeners() map[types.StoreKey][]types.WriteListener {
	keys := c.source.StoreKeysByName()
	out := make(map[types.StoreKey][]types.WriteListener, len(c.stores))
	for _, name := range c.stores {
		out[keys[name]] = []types.WriteListener{c}
	}
	return out
}

// OnWrite implements types.WriteListener. The last write to a key wins.
func (c *Capture) OnWrite(store types.StoreKey, key, value []byte, deleted bool) error {
	if c.writes != nil {
		c.writes[store.Name()][string(key)] = flat.Value{Present: !deleted, Bytes: value}
	}
	return nil
}

// ListenBeginBlock implements baseapp.ABCIListener.
func (c *Capture) ListenBeginBlock(_ context.Context, req sdk.RequestBeginBlock, _ sdk.ResponseBeginBlock) error {
	c.block = req
	return nil
}

// ListenCommit implements baseapp.ABCIListener. The block is taken here and
// not after FinalizeBlock, because Commit flushes the block state once more.
func (c *Capture) ListenCommit(_ context.Context, res sdk.ResponseCommit) error {
	if c.writes == nil {
		return nil
	}
	if err := c.emit(res.Data); err != nil {
		c.writes = nil
		c.sink.Fail(err)
	}
	return nil
}

func (c *Capture) emit(root []byte) error {
	if height := c.source.LastCommitID().Version; c.block.Header.Height != height {
		return fmt.Errorf("%w: height %d", ErrPartialBlock, height)
	}
	// A store that an upgrade deletes stays mounted until this commit.
	if now := persistentStores(c.source); !slices.Equal(now, c.stores) {
		return fmt.Errorf("%w at height %d: %v became %v",
			ErrStoresChanged, c.block.Header.Height, c.stores, now)
	}
	e := journal.Entry{Header: c.block.Header, BlockHash: c.block.Hash, Root: root}
	for _, name := range c.stores {
		s := journal.StoreWrites{Store: name}
		for _, key := range slices.Sorted(maps.Keys(c.writes[name])) {
			s.Writes = append(s.Writes, journal.Write{Key: []byte(key), New: c.writes[name][key]})
		}
		e.Stores = append(e.Stores, s)
	}
	c.clear()
	return c.sink.Append(e)
}

// ListenDeliverTx implements baseapp.ABCIListener.
func (c *Capture) ListenDeliverTx(context.Context, sdk.RequestDeliverTx, abci.ExecTxResult) error {
	return nil
}

// ListenEndBlock implements baseapp.ABCIListener.
func (c *Capture) ListenEndBlock(context.Context, sdk.RequestEndBlock, sdk.ResponseEndBlock) error {
	return nil
}

// Stream implements baseapp.StreamingService. Capturing needs no goroutine.
func (c *Capture) Stream(*sync.WaitGroup) error { return nil }

// Close implements io.Closer. The sink's owner closes the sink.
func (c *Capture) Close() error { return nil }
