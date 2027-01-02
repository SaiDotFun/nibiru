// Copyright (c) 2023-2024 Nibi, Inc.
package server

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/NibiruChain/nibiru/v2/bft/libs/service"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/evm/indexer"
)

const (
	EVMTxIndexerServiceName = "EVMTxIndexerService"

	NewBlockWaitTimeout = 60 * time.Second

	// indexerStopTimeout limits how long OnStop waits for the block in progress.
	indexerStopTimeout = 10 * time.Second

	// indexerRetryDelay is the pause after a failed call to the node. Right
	// after a restart, the node can have its last block but not yet its results.
	indexerRetryDelay = time.Second
)

// EVMTxIndexerService indexes transactions for json-rpc service.
type EVMTxIndexerService struct {
	service.BaseService

	evmTxIndexer *indexer.EVMTxIndexer
	rpcClient    cmtrpcclient.Client
	cancelFunc   context.CancelFunc
	// ready is closed once OnStart can no longer fail. OnStart itself does not
	// return while it indexes blocks.
	ready chan struct{}
	// stopped is closed once OnStart has returned and closed the database.
	stopped chan struct{}
}

// NewEVMIndexerService returns a new service instance.
func NewEVMIndexerService(evmTxIndexer *indexer.EVMTxIndexer, rpcClient cmtrpcclient.Client) *EVMTxIndexerService {
	indexerService := &EVMTxIndexerService{evmTxIndexer: evmTxIndexer, rpcClient: rpcClient, ready: make(chan struct{}), stopped: make(chan struct{})}
	indexerService.BaseService = *service.NewBaseService(nil, EVMTxIndexerServiceName, indexerService)
	return indexerService
}

// OnStart implements service.Service by subscribing for new blocks
// and indexing them by events.
func (service *EVMTxIndexerService) OnStart() error {
	ctx, cancel := context.WithCancel(context.Background())
	service.cancelFunc = cancel
	// Only this function writes to the database, so close it on the way out.
	defer func() {
		cancel()
		if err := service.evmTxIndexer.CloseDBAndExit(); err != nil {
			service.Logger.Error("Error closing indexer DB", "err", err)
		}
		close(service.stopped)
	}()

	status, err := service.rpcClient.Status(ctx)
	if err != nil {
		return err
	}

	// chainHeightStorage is used within goroutine and the indexer loop so, using atomic for read/write
	var chainHeightStorage int64
	atomic.StoreInt64(&chainHeightStorage, status.SyncInfo.LatestBlockHeight)

	newBlockSignal := make(chan struct{}, 1)
	blockHeadersChan, err := service.rpcClient.Subscribe(
		ctx,
		EVMTxIndexerServiceName,
		cmttypes.QueryForEvent(cmttypes.EventNewBlockHeader).String(),
		0,
	)
	if err != nil {
		return err
	}

	// Goroutine listening for new blocks. It keeps reading after the indexer
	// stops: the subscription is unbuffered, so an unread header would block the
	// node's event bus, and with it the node's own stop.
	go func() {
		for msg := range blockHeadersChan {
			eventDataHeader := msg.Data.(cmttypes.EventDataNewBlockHeader)
			currentChainHeight := eventDataHeader.Header.Height
			chainHeight := atomic.LoadInt64(&chainHeightStorage)
			if currentChainHeight > chainHeight {
				atomic.StoreInt64(&chainHeightStorage, currentChainHeight)
				// notify
				select {
				case newBlockSignal <- struct{}{}:
				default:
				}
			}
		}
	}()

	lastIndexedHeight, err := service.evmTxIndexer.LastIndexedBlock()
	if err != nil {
		return err
	}
	if lastIndexedHeight == -1 {
		lastIndexedHeight = atomic.LoadInt64(&chainHeightStorage)
	}

	close(service.ready)

	waitToRetry := func() {
		select {
		case <-ctx.Done():
		case <-time.After(indexerRetryDelay):
		}
	}

	// Indexer loop
	for ctx.Err() == nil {
		chainHeight := atomic.LoadInt64(&chainHeightStorage)
		if chainHeight <= lastIndexedHeight {
			// nothing to index. wait for signal of new block
			select {
			case <-ctx.Done():
			case <-newBlockSignal:
			case <-time.After(NewBlockWaitTimeout):
			}
			continue
		}
		chainStatus, err := service.rpcClient.Status(ctx)
		if err != nil {
			service.Logger.Error("failed to fetch status", "err", err)
			waitToRetry()
			continue
		}
		// Pruned node may not already have lastIndexedHeight + 1 block
		fromBlock := max(lastIndexedHeight+1, chainStatus.SyncInfo.EarliestBlockHeight)

		for i := fromBlock; i <= chainHeight && ctx.Err() == nil; i++ {
			block, err := service.rpcClient.Block(ctx, &i)
			if err != nil {
				service.Logger.Error("failed to fetch block", "height", i, "err", err)
				waitToRetry()
				break
			}
			blockResult, err := service.rpcClient.BlockResults(ctx, &i)
			if err != nil {
				service.Logger.Error("failed to fetch block result", "height", i, "err", err)
				waitToRetry()
				break
			}
			if err := service.evmTxIndexer.IndexBlock(block.Block, blockResult.TxsResults); err != nil {
				service.Logger.Error("failed to index block", "height", i, "err", err)
			}
			lastIndexedHeight = blockResult.Height
		}
	}
	return nil
}

func (service *EVMTxIndexerService) OnStop() {
	service.Logger.Info("Stopping EVMTxIndexerService")
	if service.cancelFunc != nil {
		service.Logger.Info("Calling EVMIndexerService CancelFunc")
		service.cancelFunc()
		select {
		case <-service.stopped:
		case <-time.After(indexerStopTimeout):
			service.Logger.Error("EVM indexer did not stop in time", "timeout", indexerStopTimeout)
		}
	}
}
