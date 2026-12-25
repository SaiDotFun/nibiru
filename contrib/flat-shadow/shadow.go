package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/app"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Divergence is the first difference found. A is the IAVL app or the recorded
// chain, and B is the app compared with it.
type Divergence struct {
	Height int64
	Where  string
	A, B   any
}

func (d *Divergence) Error() string {
	return fmt.Sprintf("height %d: %s differs\n  a: %s\n  b: %s",
		d.Height, d.Where, render(d.A), render(d.B))
}

func render(v any) string {
	if bz, ok := v.([]byte); ok {
		if bz == nil {
			return "absent"
		}
		return fmt.Sprintf("0x%x", bz)
	}
	return fmt.Sprintf("%v", v)
}

// Chain reads committed blocks from a node's block and state databases.
type Chain struct {
	Blocks *store.BlockStore
	States sm.Store
	// Tip is the state after the last block, which holds the hashes that block
	// Tip.LastBlockHeight+1 would carry.
	Tip sm.State
}

// Request rebuilds the FinalizeBlock request consensus sent for a height.
func (c Chain) Request(height int64) (*abci.RequestFinalizeBlock, error) {
	block, err := c.Blocks.ReadBlock(height)
	if err != nil {
		return nil, err
	}
	if block == nil {
		return nil, fmt.Errorf("block %d is not in the block store", height)
	}
	var lastVals *cmttypes.ValidatorSet
	if height > c.Tip.InitialHeight {
		if lastVals, err = c.States.LoadValidators(height - 1); err != nil {
			return nil, fmt.Errorf("validators at height %d: %w", height-1, err)
		}
	}
	return &abci.RequestFinalizeBlock{
		Header:             block.Header.ToProto(),
		Hash:               block.Hash(),
		NextValidatorsHash: block.NextValidatorsHash,
		ProposerAddress:    block.ProposerAddress,
		Height:             block.Height,
		Time:               block.Time,
		DecidedLastCommit:  sm.BuildLastCommitInfo(block, lastVals, c.Tip.InitialHeight),
		Misbehavior:        block.Evidence.Evidence.ToABCI(),
		Txs:                block.Txs.ToSliceOfBytes(),
	}, nil
}

// committedHashes returns the app hash and results hash the chain agreed on
// for a height.
func (c Chain) committedHashes(height int64) (appHash, resultsHash []byte, err error) {
	if height == c.Tip.LastBlockHeight {
		return c.Tip.AppHash, c.Tip.LastResultsHash, nil
	}
	meta := c.Blocks.LoadBlockMeta(height + 1)
	if meta == nil {
		return nil, nil, fmt.Errorf("header %d is not in the block store", height+1)
	}
	return meta.Header.AppHash, meta.Header.LastResultsHash, nil
}

// Side is one app under replay.
type Side struct {
	Name string
	App  *app.NibiruApp
	// Spent is the time spent in FinalizeBlock and Commit.
	Spent time.Duration

	keys    map[string]storetypes.StoreKey
	touched map[storeKey]struct{}
}

type storeKey struct{ store, key string }

// NewSide starts recording which keys a loaded app writes.
func NewSide(name string, nibiru *app.NibiruApp) *Side {
	s := &Side{
		Name: name, App: nibiru,
		keys:    map[string]storetypes.StoreKey{},
		touched: map[storeKey]struct{}{},
	}
	for _, key := range nibiru.GetStoreKeys() {
		if _, ok := key.(*storetypes.KVStoreKey); !ok {
			continue // transient and memory stores are not committed
		}
		s.keys[key.Name()] = key
		nibiru.CommitMultiStore().AddListeners(key, []storetypes.WriteListener{s})
	}
	return s
}

// OnWrite implements storetypes.WriteListener.
func (s *Side) OnWrite(store storetypes.StoreKey, key, _ []byte, _ bool) error {
	s.touched[storeKey{store.Name(), string(key)}] = struct{}{}
	return nil
}

func (s *Side) kv(store string) storetypes.KVStore {
	return s.App.CommitMultiStore().GetKVStore(s.keys[store])
}

// execute finalizes and commits one block. It checks that the store commits
// the hash it promised, at the block's height and time.
func (s *Side) execute(req *abci.RequestFinalizeBlock) (res *abci.ResponseFinalizeBlock, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s app panicked at height %d: %v", s.Name, req.Height, r)
		}
	}()
	clear(s.touched)
	server := s.App.ABCIServer()
	start := time.Now()
	if res, err = server.FinalizeBlock(context.Background(), req); err != nil {
		return nil, fmt.Errorf("%s app, height %d: %w", s.Name, req.Height, err)
	}
	if _, err = server.Commit(context.Background(), &abci.RequestCommit{}); err != nil {
		return nil, fmt.Errorf("%s app, commit %d: %w", s.Name, req.Height, err)
	}
	s.Spent += time.Since(start)

	id := s.App.LastCommitID()
	info, err := s.App.CommitMultiStore().GetCommitInfo(req.Height)
	if err != nil {
		return nil, fmt.Errorf("%s app, commit info %d: %w", s.Name, req.Height, err)
	}
	switch {
	case id.Version != req.Height:
		return nil, &Divergence{req.Height, s.Name + " committed height", req.Height, id.Version}
	case !bytes.Equal(id.Hash, res.AppHash):
		return nil, &Divergence{req.Height, s.Name + " working hash and commit hash", res.AppHash, id.Hash}
	case !info.Timestamp.Equal(req.Time):
		return nil, &Divergence{req.Height, s.Name + " commit time", req.Time, info.Timestamp}
	}
	return res, nil
}

// Replay runs recorded blocks through both sides up to height to and returns
// a *Divergence for the first difference. A side that is behind, for example
// after an interrupted run, first catches up alone.
//
// IAVL must reproduce the chain's app hashes up to FlatFrom. Shadow has its own
// app hash scheme unless SameHash is set.
type Replay struct {
	Chain        Chain
	IAVL, Shadow *Side
	SameHash     bool
	// FlatFrom is the first height that the chain committed on the flat store,
	// or 0. From there Shadow must reproduce the app hashes instead of IAVL.
	FlatFrom int64
	// ScanEvery compares every record each time this many blocks pass. The
	// whole state is always compared at the start and at the end.
	ScanEvery int64
	Logger    log.Logger
}

func (r Replay) Run(to int64) error {
	if to > r.Chain.Tip.LastBlockHeight {
		return fmt.Errorf("height %d is above the recorded tip %d", to, r.Chain.Tip.LastBlockHeight)
	}
	a, b := r.IAVL.App.LastBlockHeight(), r.Shadow.App.LastBlockHeight()
	if max(a, b) > to {
		return fmt.Errorf("apps are at heights %d and %d, above the target %d", a, b, to)
	}
	if a == b && a > 0 {
		if err := r.scan(a); err != nil {
			return err
		}
	}
	first := max(min(a, b)+1, r.Chain.Tip.InitialHeight)
	report := time.Now()
	for height := first; height <= to; height++ {
		if err := r.step(height, height > a, height > b); err != nil {
			return err
		}
		if time.Since(report) > 10*time.Second {
			report = time.Now()
			r.Logger.Info("replaying", "height", height, "to", to,
				r.IAVL.Name, r.IAVL.Spent, r.Shadow.Name, r.Shadow.Spent)
		}
		both := height >= a && height >= b
		if both && (height == to || height == max(a, b) ||
			r.ScanEvery > 0 && height%r.ScanEvery == 0) {
			if err := r.scan(height); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r Replay) step(height int64, runA, runB bool) error {
	req, err := r.Chain.Request(height)
	if err != nil {
		return err
	}
	onFlat := r.FlatFrom != 0 && height >= r.FlatFrom
	var resA, resB *abci.ResponseFinalizeBlock
	var errA, errB error
	if runA {
		if resA, errA = r.IAVL.execute(req); errA == nil {
			errA = r.checkRecorded(r.IAVL, resA, height, !onFlat)
		}
	}
	if runB {
		resB, errB = r.Shadow.execute(req)
	}
	if err := errors.Join(errA, errB); err != nil {
		return err
	}
	// Name the exact field first. The recorded results hash only says that
	// something in the block's results is wrong.
	if runA && runB {
		if d := diffResponses(height, resA, resB); d != nil {
			return d
		}
		if d := r.diffTouched(height); d != nil {
			return d
		}
	}
	if runB {
		return r.checkRecorded(r.Shadow, resB, height, onFlat != r.SameHash)
	}
	return nil
}

// checkRecorded compares a response with what the chain agreed on: the hash of
// every result's code, data, gas wanted and gas used, and the app hash.
func (r Replay) checkRecorded(
	s *Side, res *abci.ResponseFinalizeBlock, height int64, appHash bool,
) error {
	wantApp, wantResults, err := r.Chain.committedHashes(height)
	if err != nil {
		return err
	}
	if got := sm.TxResultsHash(res.TxResults); !bytes.Equal(wantResults, got) {
		return &Divergence{height, s.Name + " and recorded results hash", wantResults, got}
	}
	if appHash && !bytes.Equal(wantApp, res.AppHash) {
		return &Divergence{height, s.Name + " and recorded app hash", wantApp, res.AppHash}
	}
	return nil
}

// diffResponses compares everything except the app hash.
func diffResponses(height int64, a, b *abci.ResponseFinalizeBlock) *Divergence {
	var found *Divergence
	differ := func(where string, x, y any) bool {
		if found == nil && !reflect.DeepEqual(x, y) {
			found = &Divergence{height, where, x, y}
		}
		return found != nil
	}
	events := func(where string, x, y []abci.Event) bool {
		for i := range min(len(x), len(y)) {
			if differ(fmt.Sprintf("%sevent %d", where, i), x[i], y[i]) {
				return true
			}
		}
		return differ(where+"event count", len(x), len(y))
	}

	for i := range min(len(a.TxResults), len(b.TxResults)) {
		x, y, tx := a.TxResults[i], b.TxResults[i], fmt.Sprintf("tx %d ", i)
		if differ(tx+"code", x.Code, y.Code) ||
			differ(tx+"codespace", x.Codespace, y.Codespace) ||
			differ(tx+"gas used", x.GasUsed, y.GasUsed) ||
			differ(tx+"gas wanted", x.GasWanted, y.GasWanted) ||
			events(tx, x.Events, y.Events) ||
			differ(tx+"data", x.Data, y.Data) ||
			differ(tx+"log", x.Log, y.Log) ||
			differ(tx+"info", x.Info, y.Info) {
			return found
		}
	}
	_ = differ("tx result count", len(a.TxResults), len(b.TxResults)) ||
		events("block ", a.Events, b.Events) ||
		differ("validator updates", a.ValidatorUpdates, b.ValidatorUpdates) ||
		differ("consensus param updates", a.ConsensusParamUpdates, b.ConsensusParamUpdates) ||
		differ("next block commit wait", a.NextBlockCommitWait, b.NextBlockCommitWait)
	return found
}

// diffTouched compares the committed value of each key either app wrote.
func (r Replay) diffTouched(height int64) *Divergence {
	var keys []storeKey
	for k := range r.IAVL.touched {
		keys = append(keys, k)
	}
	for k := range r.Shadow.touched {
		if _, ok := r.IAVL.touched[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(x, y storeKey) int {
		return bytes.Compare([]byte(x.store+"\x00"+x.key), []byte(y.store+"\x00"+y.key))
	})
	for _, k := range keys {
		a := r.IAVL.kv(k.store).Get([]byte(k.key))
		b := r.Shadow.kv(k.store).Get([]byte(k.key))
		if d := diffValue(height, k.store, []byte(k.key), a, b); d != nil {
			return d
		}
	}
	return nil
}

func diffValue(height int64, store string, key, a, b []byte) *Divergence {
	if (a == nil) == (b == nil) && bytes.Equal(a, b) {
		return nil
	}
	return &Divergence{height, fmt.Sprintf("store %s key 0x%x", store, key), a, b}
}

// scan compares every committed record of every persistent store.
func (r Replay) scan(height int64) error {
	start := time.Now()
	var names []string
	for name := range r.IAVL.keys {
		names = append(names, name)
	}
	slices.Sort(names)
	records := 0
	for _, name := range names {
		n, err := scanStore(height, name, r.IAVL.kv(name), r.Shadow.kv(name))
		if err != nil {
			return err
		}
		records += n
	}
	r.Logger.Info("state matches", "height", height, "stores", len(names),
		"records", records, "took", time.Since(start))
	return nil
}

func scanStore(height int64, name string, a, b storetypes.KVStore) (records int, err error) {
	ia, ib := a.Iterator(nil, nil), b.Iterator(nil, nil)
	defer func() { err = errors.Join(err, ia.Error(), ib.Error(), ia.Close(), ib.Close()) }()
	for ; ia.Valid() && ib.Valid(); ia.Next() {
		switch bytes.Compare(ia.Key(), ib.Key()) {
		case -1:
			return records, diffValue(height, name, ia.Key(), ia.Value(), nil)
		case 1:
			return records, diffValue(height, name, ib.Key(), nil, ib.Value())
		}
		if d := diffValue(height, name, ia.Key(), ia.Value(), ib.Value()); d != nil {
			return records, d
		}
		records++
		ib.Next()
	}
	if ia.Valid() {
		return records, diffValue(height, name, ia.Key(), ia.Value(), nil)
	}
	if ib.Valid() {
		return records, diffValue(height, name, ib.Key(), nil, ib.Value())
	}
	return records, nil
}

// InitChain starts an empty app from genesis as consensus does.
func InitChain(s *Side, genesis *cmttypes.GenesisDoc) (*abci.ResponseInitChain, error) {
	validators := make([]*cmttypes.Validator, len(genesis.Validators))
	for i, v := range genesis.Validators {
		validators[i] = cmttypes.NewValidator(v.PubKey, v.Power)
	}
	params := genesis.ConsensusParams.ToProto()
	return s.App.ABCIServer().InitChain(context.Background(), &abci.RequestInitChain{
		Time:            genesis.GenesisTime,
		ChainId:         genesis.ChainID,
		InitialHeight:   genesis.InitialHeight,
		ConsensusParams: &params,
		Validators:      cmttypes.TM2PB.ValidatorUpdates(cmttypes.NewValidatorSet(validators)),
		AppStateBytes:   genesis.AppState,
	})
}
