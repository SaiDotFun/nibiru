package flatswitch

import (
	"context"
	"fmt"
	"sync"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

var _ baseapp.StreamingService = (*Gate)(nil)

// Gate keeps an app on IAVL from running the switch height. Asking the node to
// stop is not enough, because consensus may start the next block first.
type Gate struct {
	height int64
	stop   func()
	block  int64
}

// AttachGate makes app refuse block height and everything above it, and calls
// stop once height-1 has committed. stop must not wait for the app.
func AttachGate(app *baseapp.BaseApp, height int64, stop func()) {
	app.SetStreamingService(&Gate{height: height, stop: stop})
}

// ListenBeginBlock implements baseapp.ABCIListener. BaseApp panics on the error,
// before the block can commit anything.
func (g *Gate) ListenBeginBlock(_ context.Context, req sdk.RequestBeginBlock, _ sdk.ResponseBeginBlock) error {
	if g.block = req.Header.Height; g.block >= g.height {
		return fmt.Errorf("block %d runs on the flat store: restart the node to switch", g.block)
	}
	return nil
}

// ListenCommit implements baseapp.ABCIListener.
func (g *Gate) ListenCommit(context.Context, sdk.ResponseCommit) error {
	if g.block == g.height-1 {
		g.stop()
	}
	return nil
}

// ListenDeliverTx implements baseapp.ABCIListener.
func (*Gate) ListenDeliverTx(context.Context, sdk.RequestDeliverTx, abci.ExecTxResult) error {
	return nil
}

// ListenEndBlock implements baseapp.ABCIListener.
func (*Gate) ListenEndBlock(context.Context, sdk.RequestEndBlock, sdk.ResponseEndBlock) error {
	return nil
}

// Listeners implements baseapp.StreamingService. The gate reads no writes.
func (*Gate) Listeners() map[types.StoreKey][]types.WriteListener { return nil }

// Stream implements baseapp.StreamingService.
func (*Gate) Stream(*sync.WaitGroup) error { return nil }

// Close implements io.Closer.
func (*Gate) Close() error { return nil }
