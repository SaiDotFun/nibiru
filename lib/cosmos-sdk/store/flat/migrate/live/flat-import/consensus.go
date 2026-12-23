//go:build pebbledb

package main

import (
	"bytes"
	"fmt"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"

	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
)

// checkConsensus requires hash to be the app hash that the node's consensus
// databases expect after height.
func checkConsensus(state, blocks dbm.DB, height int64, hash []byte) error {
	want, from, err := expectedAppHash(state, blocks, height)
	if err != nil {
		return fmt.Errorf("app hash after height %d: %w", height, err)
	}
	if !bytes.Equal(want, hash) {
		return fmt.Errorf("the imported IAVL app hash at height %d is %X, but %s has %X", height, hash, from, want)
	}
	return nil
}

// expectedAppHash prefers the header of the next block, which validators agreed
// on. At the tip there is none, and the node's own record has to do.
func expectedAppHash(state, blocks dbm.DB, height int64) (hash []byte, from string, err error) {
	if meta := store.NewBlockStore(blocks).LoadBlockMeta(height + 1); meta != nil {
		return meta.Header.AppHash, fmt.Sprintf("the header of block %d", height+1), nil
	}
	states := sm.NewStore(state, sm.StoreOptions{})
	last, err := states.Load()
	if err != nil {
		return nil, "", err
	}
	switch last.LastBlockHeight {
	case height:
		return last.AppHash, "the consensus state", nil
	case height - 1:
		// The node stopped after the application committed the block and before
		// consensus saved its state. It saved the block's result before both.
		res, err := states.LoadLastFinalizeBlockResponse(height)
		if err != nil {
			return nil, "", err
		}
		return res.AppHash, "the last block result", nil
	}
	return nil, "", fmt.Errorf("block %d is not stored and the consensus state is at height %d",
		height+1, last.LastBlockHeight)
}
