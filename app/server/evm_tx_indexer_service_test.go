package server

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/evm/indexer"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

// indexerRPC answers the calls that the indexer makes while it starts.
type indexerRPC struct {
	cmtrpcclient.Client
	statusErr, subscribeErr error
	headers                 chan coretypes.ResultEvent
}

func (c indexerRPC) Status(context.Context) (*coretypes.ResultStatus, error) {
	return new(coretypes.ResultStatus), c.statusErr
}

func (c indexerRPC) Subscribe(context.Context, string, string, ...int) (<-chan coretypes.ResultEvent, error) {
	return c.headers, c.subscribeErr
}

// watchedDB records whether it is closed, and any batch opened after that.
type watchedDB struct {
	dbm.DB
	closed, usedAfterClose atomic.Bool
}

func (db *watchedDB) Close() error {
	db.closed.Store(true)
	return db.DB.Close()
}

func (db *watchedDB) NewBatch() dbm.Batch {
	if db.closed.Load() {
		db.usedAfterClose.Store(true)
	}
	return db.DB.NewBatch()
}

// unreadableDB fails when the indexer looks up its last block.
type unreadableDB struct {
	dbm.DB
	err error
}

func (db unreadableDB) ReverseIterator(_, _ []byte) (dbm.Iterator, error) {
	return nil, db.err
}

// requireHeadersRead sends headers the way the node does: it waits until each is
// read, also after the indexer has ended.
func requireHeadersRead(t *testing.T, headers chan<- coretypes.ResultEvent) {
	for height := int64(1); height <= 3; height++ {
		header := cmttypes.EventDataNewBlockHeader{Header: cmttypes.Header{Height: height}}
		select {
		case headers <- coretypes.ResultEvent{Data: header}:
		case <-time.After(5 * time.Second):
			require.Fail(t, "header not read", "height %d", height)
		}
	}
}

func TestOpenEVMIndexer(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Logger = log.NewNopLogger()

	// An error during setup stops the node from starting.
	wantErr := errors.New("setup failed")
	for _, rpc := range []indexerRPC{{statusErr: wantErr}, {subscribeErr: wantErr}} {
		db := &watchedDB{DB: dbm.NewMemDB()}
		_, _, err := OpenEVMIndexer(ctx, db, client.Context{}.WithClient(rpc))
		require.ErrorIs(t, err, wantErr)
		require.True(t, db.closed.Load())
	}
	unreadable := unreadableDB{DB: dbm.NewMemDB(), err: wantErr}
	headers := make(chan coretypes.ResultEvent)
	_, _, err := OpenEVMIndexer(ctx, unreadable, client.Context{}.WithClient(indexerRPC{headers: headers}))
	require.ErrorIs(t, err, wantErr)
	requireHeadersRead(t, headers)

	// Once it opens, stopping it at once closes the database.
	db := &watchedDB{DB: dbm.NewMemDB()}
	headers = make(chan coretypes.ResultEvent)
	_, indexerService, err := OpenEVMIndexer(ctx, db, client.Context{}.WithClient(indexerRPC{headers: headers}))
	require.NoError(t, err)
	require.NoError(t, indexerService.Stop())
	require.True(t, db.closed.Load())
	requireHeadersRead(t, headers)
}

// longChainRPC serves a chain with far more blocks than a test can index.
type longChainRPC struct {
	indexerRPC
	served *atomic.Int64
}

func (longChainRPC) Status(context.Context) (*coretypes.ResultStatus, error) {
	status := new(coretypes.ResultStatus)
	status.SyncInfo.LatestBlockHeight = math.MaxInt64 - 1
	return status, nil
}

func (c longChainRPC) Block(_ context.Context, height *int64) (*coretypes.ResultBlock, error) {
	c.served.Add(1)
	return &coretypes.ResultBlock{Block: &cmttypes.Block{Header: cmttypes.Header{Height: *height}}}, nil
}

func (longChainRPC) BlockResults(_ context.Context, height *int64) (*coretypes.ResultBlockResults, error) {
	return &coretypes.ResultBlockResults{Height: *height}, nil
}

func TestStopEVMIndexerDuringCatchUp(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Logger = log.NewNopLogger()
	db := &watchedDB{DB: dbm.NewMemDB()}
	require.NoError(t, db.Set(indexer.TxIndexKey(1, 0), []byte{1})) // resume after block 1
	rpc := longChainRPC{served: new(atomic.Int64)}

	_, indexerService, err := OpenEVMIndexer(ctx, db, client.Context{}.WithClient(rpc))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return rpc.served.Load() > 10 }, 10*time.Second, time.Millisecond)
	require.NoError(t, indexerService.Stop())

	require.True(t, db.closed.Load(), "Stop returned before the database was closed")
	served := rpc.served.Load()
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, served, rpc.served.Load(), "still indexing after Stop")
	require.False(t, db.usedAfterClose.Load(), "wrote to the closed database")
}

// failOnceRPC serves a long chain and fails one call of one method.
type failOnceRPC struct {
	longChainRPC
	method string
	failOn int64 // number of the failing call, from 1
	calls  *atomic.Int64
	failed chan time.Time
	next   chan time.Time // the first call after the failed one
}

func (c failOnceRPC) call(method string) error {
	if method != c.method {
		return nil
	}
	switch c.calls.Add(1) {
	case c.failOn:
		c.failed <- time.Now()
		return errors.New("not available yet")
	case c.failOn + 1:
		c.next <- time.Now()
	}
	return nil
}

func (c failOnceRPC) Status(ctx context.Context) (*coretypes.ResultStatus, error) {
	if err := c.call("Status"); err != nil {
		return nil, err
	}
	return c.longChainRPC.Status(ctx)
}

func (c failOnceRPC) Block(ctx context.Context, height *int64) (*coretypes.ResultBlock, error) {
	if err := c.call("Block"); err != nil {
		return nil, err
	}
	return c.longChainRPC.Block(ctx, height)
}

func (c failOnceRPC) BlockResults(ctx context.Context, height *int64) (*coretypes.ResultBlockResults, error) {
	if err := c.call("BlockResults"); err != nil {
		return nil, err
	}
	return c.longChainRPC.BlockResults(ctx, height)
}

func newFailOnceRPC(method string, failOn int64) failOnceRPC {
	return failOnceRPC{
		longChainRPC: longChainRPC{served: new(atomic.Int64)},
		method:       method,
		failOn:       failOn,
		calls:        new(atomic.Int64),
		failed:       make(chan time.Time, 1),
		next:         make(chan time.Time, 1),
	}
}

// startEVMIndexer starts the indexer on a database that ends at block 1.
func startEVMIndexer(t *testing.T, rpc cmtrpcclient.Client) *EVMTxIndexerService {
	ctx := sdkserver.NewDefaultContext()
	ctx.Logger = log.NewNopLogger()
	db := dbm.NewMemDB()
	require.NoError(t, db.Set(indexer.TxIndexKey(1, 0), []byte{1}))
	_, indexerService, err := OpenEVMIndexer(ctx, db, client.Context{}.WithClient(rpc))
	require.NoError(t, err)
	return indexerService
}

func TestEVMIndexerWaitsBeforeRetry(t *testing.T) {
	for _, tc := range []struct {
		method string
		failOn int64
	}{
		{"Status", 2}, // the first call is part of the setup
		{"Block", 1},
		{"BlockResults", 1},
	} {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			rpc := newFailOnceRPC(tc.method, tc.failOn)
			indexerService := startEVMIndexer(t, rpc)

			failed := <-rpc.failed
			select {
			case next := <-rpc.next:
				require.GreaterOrEqual(t, next.Sub(failed), indexerRetryDelay)
			case <-time.After(30 * time.Second):
				require.Fail(t, "the indexer did not try again")
			}
			require.NoError(t, indexerService.Stop())
		})
	}
}

func TestStopEVMIndexerDuringRetryPause(t *testing.T) {
	rpc := newFailOnceRPC("BlockResults", 1)
	indexerService := startEVMIndexer(t, rpc)

	<-rpc.failed
	start := time.Now()
	require.NoError(t, indexerService.Stop())
	require.Less(t, time.Since(start), indexerRetryDelay/2, "Stop waited for the pause")
	require.Empty(t, rpc.next, "tried again after Stop")
}
