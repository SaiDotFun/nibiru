package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"sync"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
)

const (
	snapshotInterval = 20
	snapshotsKept    = 4
	chunkSize        = 256 * 1024
)

type pair struct{ Key, Value []byte }

// snapshotApp is the kvstore with snapshots of its whole database.
type snapshotApp struct {
	*kvstore.Application
	db dbm.DB

	mu        sync.Mutex
	height    int64
	snapshots map[int64][]byte

	offer    *abci.Snapshot
	restored []byte
}

func newApp() *snapshotApp {
	db := dbm.NewMemDB()
	return &snapshotApp{
		Application: kvstore.NewApplication(db),
		db:          db,
		snapshots:   map[int64][]byte{},
	}
}

// Info forgets a block that was run but not committed. A node calls this when it
// connects, and expects what an application has after a restart.
func (a *snapshotApp) Info(ctx context.Context, r *abci.RequestInfo) (*abci.ResponseInfo, error) {
	a.Application = kvstore.NewApplication(a.db)
	return a.Application.Info(ctx, r)
}

func (a *snapshotApp) FinalizeBlock(ctx context.Context, r *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	a.height = r.Height
	return a.Application.FinalizeBlock(ctx, r)
}

func (a *snapshotApp) Commit(ctx context.Context, r *abci.RequestCommit) (*abci.ResponseCommit, error) {
	res, err := a.Application.Commit(ctx, r)
	if err != nil || a.height%snapshotInterval != 0 {
		return res, err
	}
	iter, err := a.db.Iterator(nil, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var pairs []pair
	for ; iter.Valid(); iter.Next() {
		pairs = append(pairs, pair{bytes.Clone(iter.Key()), bytes.Clone(iter.Value())})
	}
	if err := iter.Error(); err != nil {
		return nil, err
	}
	var data bytes.Buffer
	if err := gob.NewEncoder(&data).Encode(pairs); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.snapshots[a.height] = data.Bytes()
	delete(a.snapshots, a.height-snapshotsKept*snapshotInterval)
	return res, nil
}

func (a *snapshotApp) ListSnapshots(context.Context, *abci.RequestListSnapshots) (*abci.ResponseListSnapshots, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	res := &abci.ResponseListSnapshots{}
	for height, data := range a.snapshots {
		hash := sha256.Sum256(data)
		res.Snapshots = append(res.Snapshots, &abci.Snapshot{
			Height: uint64(height),
			Format: 1,
			Chunks: uint32((len(data) + chunkSize - 1) / chunkSize),
			Hash:   hash[:],
		})
	}
	return res, nil
}

func (a *snapshotApp) LoadSnapshotChunk(_ context.Context, r *abci.RequestLoadSnapshotChunk) (*abci.ResponseLoadSnapshotChunk, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	data := a.snapshots[int64(r.Height)]
	start := int(r.Chunk) * chunkSize
	if r.Format != 1 || start >= len(data) {
		return &abci.ResponseLoadSnapshotChunk{}, nil
	}
	return &abci.ResponseLoadSnapshotChunk{Chunk: data[start:min(start+chunkSize, len(data))]}, nil
}

func (a *snapshotApp) OfferSnapshot(_ context.Context, r *abci.RequestOfferSnapshot) (*abci.ResponseOfferSnapshot, error) {
	if r.Snapshot.Format != 1 {
		return &abci.ResponseOfferSnapshot{Result: abci.ResponseOfferSnapshot_REJECT_FORMAT}, nil
	}
	a.offer, a.restored = r.Snapshot, nil
	return &abci.ResponseOfferSnapshot{Result: abci.ResponseOfferSnapshot_ACCEPT}, nil
}

func (a *snapshotApp) ApplySnapshotChunk(_ context.Context, r *abci.RequestApplySnapshotChunk) (*abci.ResponseApplySnapshotChunk, error) {
	a.restored = append(a.restored, r.Chunk...)
	accept := &abci.ResponseApplySnapshotChunk{Result: abci.ResponseApplySnapshotChunk_ACCEPT}
	if r.Index+1 < a.offer.Chunks {
		return accept, nil
	}
	hash := sha256.Sum256(a.restored)
	var pairs []pair
	if !bytes.Equal(hash[:], a.offer.Hash) ||
		gob.NewDecoder(bytes.NewReader(a.restored)).Decode(&pairs) != nil {
		return &abci.ResponseApplySnapshotChunk{Result: abci.ResponseApplySnapshotChunk_REJECT_SNAPSHOT}, nil
	}
	db := dbm.NewMemDB()
	for _, p := range pairs {
		if err := db.Set(p.Key, p.Value); err != nil {
			return nil, err
		}
	}
	a.db, a.Application, a.restored = db, kvstore.NewApplication(db), nil
	return accept, nil
}
