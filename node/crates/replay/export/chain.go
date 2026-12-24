package main

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"

	dbm "github.com/cometbft/cometbft-db"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
)

// chain reads what consensus stored in a node's home.
type chain struct {
	dbs     []dbm.DB
	blocks  *store.BlockStore
	states  sm.Store
	tip     sm.State
	genesis *cmttypes.GenesisDoc
}

func openChain(home, backend string) (_ *chain, err error) {
	c := new(chain)
	defer func() {
		if err != nil {
			err = errors.Join(err, c.close())
		}
	}()
	for _, name := range []string{"blockstore", "state"} {
		db, err := dbm.NewDB(name, dbm.BackendType(backend), filepath.Join(home, "data"))
		if err != nil {
			return nil, fmt.Errorf("open %s in %s: %w", name, home, err)
		}
		c.dbs = append(c.dbs, db)
	}
	c.blocks = store.NewBlockStore(c.dbs[0])
	c.states = sm.NewStore(c.dbs[1], sm.StoreOptions{})
	if c.tip, err = c.states.Load(); err != nil {
		return nil, err
	}
	if c.tip.IsEmpty() {
		return nil, fmt.Errorf("%s holds no committed block", home)
	}
	c.genesis, err = cmttypes.GenesisDocFromFile(filepath.Join(home, "config", "genesis.json"))
	return c, err
}

func (c *chain) close() error {
	var errs []error
	for _, db := range c.dbs {
		errs = append(errs, db.Close())
	}
	return errors.Join(errs...)
}

// initChain is the request that consensus sends to an empty application.
func (c *chain) initChain() *abci.RequestInitChain {
	validators := make([]*cmttypes.Validator, len(c.genesis.Validators))
	for i, v := range c.genesis.Validators {
		validators[i] = cmttypes.NewValidator(v.PubKey, v.Power)
	}
	params := c.genesis.ConsensusParams.ToProto()
	return &abci.RequestInitChain{
		Time:            c.genesis.GenesisTime,
		ChainId:         c.genesis.ChainID,
		InitialHeight:   c.genesis.InitialHeight,
		ConsensusParams: &params,
		Validators:      cmttypes.TM2PB.ValidatorUpdates(cmttypes.NewValidatorSet(validators)),
		AppStateBytes:   c.genesis.AppState,
	}
}

// finalizeBlock rebuilds the request that consensus sent for a height.
func (c *chain) finalizeBlock(height int64) (*abci.RequestFinalizeBlock, error) {
	block, err := c.blocks.ReadBlock(height)
	if err != nil {
		return nil, err
	}
	if block == nil {
		return nil, fmt.Errorf("no block at height %d; the store starts at %d", height, c.blocks.Base())
	}
	var lastValidators *cmttypes.ValidatorSet
	if height > c.genesis.InitialHeight {
		if lastValidators, err = c.states.LoadValidators(height - 1); err != nil {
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
		DecidedLastCommit:  sm.BuildLastCommitInfo(block, lastValidators, c.genesis.InitialHeight),
		Misbehavior:        block.Evidence.Evidence.ToABCI(),
		Txs:                block.Txs.ToSliceOfBytes(),
	}, nil
}

// check compares a response with the hashes the chain committed for a height.
func (c *chain) check(height int64, response *abci.ResponseFinalizeBlock) error {
	appHash, resultsHash := c.tip.AppHash, c.tip.LastResultsHash
	if height != c.tip.LastBlockHeight {
		meta := c.blocks.LoadBlockMeta(height + 1)
		if meta == nil {
			return fmt.Errorf("no header at height %d to check block %d with", height+1, height)
		}
		appHash, resultsHash = meta.Header.AppHash, meta.Header.LastResultsHash
	}
	if got := sm.TxResultsHash(response.TxResults); !bytes.Equal(got, resultsHash) {
		return fmt.Errorf("results at height %d hash to %X, but the chain committed %X", height, got, resultsHash)
	}
	if !bytes.Equal(response.AppHash, appHash) {
		return fmt.Errorf("the app hash at height %d is %X, but the chain committed %X", height, response.AppHash, appHash)
	}
	return nil
}
