package baseapp

import (
	"context"
	"fmt"
	"io"
	"sync"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"

	store "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// ABCIListener interface used to hook into the ABCI message processing of the BaseApp.
// the error results are propagated to consensus state machine,
// if you don't want to affect consensus, handle the errors internally and always return `nil` in these APIs.
type ABCIListener interface {
	// ListenBeginBlock updates the streaming service with the latest BeginBlock messages
	ListenBeginBlock(ctx context.Context, req sdk.RequestBeginBlock, res sdk.ResponseBeginBlock) error
	// ListenEndBlock updates the steaming service with the latest EndBlock messages
	ListenEndBlock(ctx context.Context, req sdk.RequestEndBlock, res sdk.ResponseEndBlock) error
	// ListenDeliverTx updates the steaming service with the latest DeliverTx messages
	ListenDeliverTx(ctx context.Context, req sdk.RequestDeliverTx, res abci.ExecTxResult) error
	// ListenCommit updates the steaming service with the latest Commit event
	ListenCommit(ctx context.Context, res sdk.ResponseCommit) error
}

// RestartError refuses a block because the node has to restart before it runs
// this height. A listener returns it from ListenBeginBlock. FinalizeBlock then
// returns it as an error, and nothing of the block is kept, while every other
// listener error panics. bft cannot import this package, so it finds the error
// with errors.As and an interface that has RestartHeight.
type RestartError struct {
	Height int64
	Reason string
}

func (e RestartError) Error() string {
	return fmt.Sprintf("restart the node to run block %d: %s", e.Height, e.Reason)
}

// RestartHeight is the first height that this process does not run.
func (e RestartError) RestartHeight() int64 { return e.Height }

// StreamingService interface for registering WriteListeners with the BaseApp and updating the service with the ABCI messages using the hooks
type StreamingService interface {
	// Stream is the streaming service loop, awaits kv pairs and writes them to some destination stream or file
	Stream(wg *sync.WaitGroup) error
	// Listeners returns the streaming service's listeners for the BaseApp to register
	Listeners() map[store.StoreKey][]store.WriteListener
	// ABCIListener interface for hooking into the ABCI messages from inside the BaseApp
	ABCIListener
	// Closer interface
	io.Closer
}
