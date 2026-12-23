package journal

import (
	"context"
	"maps"
	"slices"
	"sync"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

var (
	_ baseapp.StreamingService = (*Capture)(nil)
	_ types.WriteListener      = (*Capture)(nil)
)

// Capture journals each block that a BaseApp commits. Register it with
// SetStreamingService. It never returns an error to the app: a failure is
// logged, recording stops, and Journal.Wait reports it to the replayer.
type Capture struct {
	journal *Journal
	logger  log.Logger
	keys    []types.StoreKey
	block   sdk.RequestBeginBlock
	writes  map[string]map[string]flat.Value
	stopped bool
}

// NewCapture records the given persistent stores. Leave out transient and
// memory stores.
func NewCapture(j *Journal, logger log.Logger, keys []types.StoreKey) *Capture {
	c := &Capture{journal: j, logger: logger, keys: keys}
	c.clear()
	return c
}

func (c *Capture) clear() {
	c.writes = make(map[string]map[string]flat.Value, len(c.keys))
	for _, key := range c.keys {
		c.writes[key.Name()] = map[string]flat.Value{}
	}
}

// Listeners implements baseapp.StreamingService.
func (c *Capture) Listeners() map[types.StoreKey][]types.WriteListener {
	out := make(map[types.StoreKey][]types.WriteListener, len(c.keys))
	for _, key := range c.keys {
		out[key] = []types.WriteListener{c}
	}
	return out
}

// OnWrite implements types.WriteListener. Later writes to a key win.
func (c *Capture) OnWrite(store types.StoreKey, key, value []byte, deleted bool) error {
	if !c.stopped {
		c.writes[store.Name()][string(key)] = flat.Value{Present: !deleted, Bytes: value}
	}
	return nil
}

// ListenBeginBlock implements baseapp.ABCIListener.
func (c *Capture) ListenBeginBlock(_ context.Context, req sdk.RequestBeginBlock, _ sdk.ResponseBeginBlock) error {
	c.block = req
	return nil
}

// ListenCommit implements baseapp.ABCIListener. The app store has already
// committed the block, so a crash before Append returns leaves a gap that
// Journal.Recover finds.
func (c *Capture) ListenCommit(_ context.Context, res sdk.ResponseCommit) error {
	if c.stopped {
		return nil
	}
	e := Entry{Header: c.block.Header, BlockHash: c.block.Hash, Root: res.Data}
	for _, name := range slices.Sorted(maps.Keys(c.writes)) {
		s := StoreWrites{Store: name}
		for _, key := range slices.Sorted(maps.Keys(c.writes[name])) {
			s.Writes = append(s.Writes, Write{Key: []byte(key), New: c.writes[name][key]})
		}
		e.Stores = append(e.Stores, s)
	}
	c.clear()
	if err := c.journal.Append(e); err != nil {
		c.stopped, c.writes = true, nil
		c.logger.Error("stopped recording blocks for the flat store", "height", e.Height(), "err", err)
	}
	return nil
}

// ListenDeliverTx implements baseapp.ABCIListener.
func (c *Capture) ListenDeliverTx(context.Context, sdk.RequestDeliverTx, abci.ExecTxResult) error {
	return nil
}

// ListenEndBlock implements baseapp.ABCIListener.
func (c *Capture) ListenEndBlock(context.Context, sdk.RequestEndBlock, sdk.ResponseEndBlock) error {
	return nil
}

// Stream implements baseapp.StreamingService. Recording needs no goroutine.
func (c *Capture) Stream(*sync.WaitGroup) error { return nil }

// Close implements io.Closer. The journal's owner closes the journal.
func (c *Capture) Close() error { return nil }
