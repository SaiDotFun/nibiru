package evmstate

import (
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachemulti"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// flatSnapshots lets consecutive snapshots of an [SDB] share one store layer
// with an undo log, so that reads do not get slower with each EVM call.
//
// A context given to other code, such as a precompile, keeps a layer of its
// own. The next snapshot after that opens a new layer.
type flatSnapshots struct {
	enabled bool

	log       *cachekv.UndoLog // of the current layer, nil for the root context
	handedOut bool             // other code may hold the context of the current layer
	shared    bool             // the current layer holds more than one snapshot
	marks     []flatMark       // one per saved context
}

// flatMark describes the layer at the time of a snapshot.
type flatMark struct {
	log       *cachekv.UndoLog
	len       int
	handedOut bool
	shared    bool
}

// SetFlatSnapshots turns shared snapshot layers on or off.
func (k *Keeper) SetFlatSnapshots(enabled bool) { k.flatSnapshots = enabled }

// snapshot returns the context to continue with after a snapshot of "ctx".
func (f *flatSnapshots) snapshot(ctx sdk.Context) sdk.Context {
	if !f.enabled {
		return ctx.WithMultiStore(ctx.MultiStore().CacheMultiStore())
	}
	mark := flatMark{log: f.log, handedOut: f.handedOut, shared: f.shared}
	if f.log != nil && !f.handedOut {
		mark.len = f.log.Mark()
		f.marks = append(f.marks, mark)
		f.shared = true
		return ctx
	}
	f.marks = append(f.marks, mark)
	return f.newLayer(ctx)
}

func (f *flatSnapshots) newLayer(ctx sdk.Context) sdk.Context {
	ms := ctx.MultiStore().CacheMultiStore()
	f.log, f.handedOut, f.shared = new(cachekv.UndoLog), false, false
	ms.(cachemulti.Store).SetUndoLog(f.log)
	return ctx.WithMultiStore(ms)
}

// revert goes back to the layer of snapshot "revid". Writes to that layer are
// undone only if the snapshot shared it. Otherwise dropping the layers above is
// enough.
func (f *flatSnapshots) revert(revid int) {
	if !f.enabled {
		return
	}
	mark := f.marks[revid]
	f.marks = f.marks[:revid]
	f.log, f.handedOut, f.shared = mark.log, mark.handedOut, mark.shared
	if mark.log != nil && !mark.handedOut {
		mark.log.RevertTo(mark.len)
	}
}

// handOut prepares the current context for use by other code.
func (f *flatSnapshots) handOut(s *SDB) {
	if !f.enabled || f.handedOut {
		return
	}
	if f.shared {
		s.evmTxCtx = f.newLayer(s.evmTxCtx)
	}
	f.handedOut = true
}

// committed is called after all layers are written to the root context.
func (f *flatSnapshots) committed() {
	if !f.enabled {
		return
	}
	for _, mark := range f.marks {
		if mark.log != nil {
			mark.log.Reset()
		}
	}
	if f.log != nil {
		f.log.Reset()
	}
	f.handedOut = true
}
