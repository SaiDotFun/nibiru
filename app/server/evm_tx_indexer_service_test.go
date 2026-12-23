package server

import (
	"context"
	"errors"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

// indexerRPC answers the calls that the indexer makes while it starts.
type indexerRPC struct {
	cmtrpcclient.Client
	statusErr, subscribeErr error
}

func (c indexerRPC) Status(context.Context) (*coretypes.ResultStatus, error) {
	return new(coretypes.ResultStatus), c.statusErr
}

func (c indexerRPC) Subscribe(context.Context, string, string, ...int) (<-chan coretypes.ResultEvent, error) {
	return make(chan coretypes.ResultEvent), c.subscribeErr
}

// closeDB reports when the indexer closes its database.
type closeDB struct {
	dbm.DB
	closed chan struct{}
}

func (db closeDB) Close() error {
	close(db.closed)
	return db.DB.Close()
}

// unreadableDB fails when the indexer looks up its last block.
type unreadableDB struct {
	dbm.DB
	err error
}

func (db unreadableDB) ReverseIterator(_, _ []byte) (dbm.Iterator, error) {
	return nil, db.err
}

func TestOpenEVMIndexer(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Logger = log.NewNopLogger()

	// An error during setup stops the node from starting.
	wantErr := errors.New("setup failed")
	for _, rpc := range []indexerRPC{{statusErr: wantErr}, {subscribeErr: wantErr}} {
		_, _, err := OpenEVMIndexer(ctx, dbm.NewMemDB(), client.Context{}.WithClient(rpc))
		require.ErrorIs(t, err, wantErr)
	}
	_, _, err := OpenEVMIndexer(ctx, unreadableDB{err: wantErr}, client.Context{}.WithClient(indexerRPC{}))
	require.ErrorIs(t, err, wantErr)

	// Once it opens, stopping it at once closes the database.
	db := closeDB{DB: dbm.NewMemDB(), closed: make(chan struct{})}
	_, indexerService, err := OpenEVMIndexer(ctx, db, client.Context{}.WithClient(indexerRPC{}))
	require.NoError(t, err)
	require.NoError(t, indexerService.Stop())
	select {
	case <-db.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the indexer did not close its database")
	}
}
