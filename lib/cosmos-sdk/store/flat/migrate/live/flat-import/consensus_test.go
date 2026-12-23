//go:build pebbledb

package main

import (
	"bytes"
	"testing"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmtversion "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/version"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/bft/version"
)

// saveState writes a consensus state whose last block is height.
func saveState(t *testing.T, db dbm.DB, height int64, appHash []byte) {
	t.Helper()
	vals, _ := cmttypes.RandValidatorSet(1, 10)
	require.NoError(t, sm.NewStore(db, sm.StoreOptions{}).Bootstrap(sm.State{
		ChainID: "test", InitialHeight: 1,
		LastBlockHeight: height, LastBlockTime: time.Unix(1_700_000_000, 0).UTC(), AppHash: appHash,
		LastValidators: vals, Validators: vals, NextValidators: vals,
		ConsensusParams:                  *cmttypes.DefaultConsensusParams(),
		LastHeightConsensusParamsChanged: height + 1, LastHeightValidatorsChanged: height + 1,
	}))
}

// saveBlock writes a block whose header carries appHash.
func saveBlock(t *testing.T, db dbm.DB, height int64, appHash []byte) {
	t.Helper()
	hash := bytes.Repeat([]byte{1}, 32)
	block := &cmttypes.Block{
		Header: cmttypes.Header{
			Version: cmtversion.Consensus{Block: version.BlockProtocol},
			ChainID: "test", Height: height, Time: time.Unix(1_700_000_000, 0).UTC(), AppHash: appHash,
			LastCommitHash: hash, DataHash: hash, ValidatorsHash: hash, NextValidatorsHash: hash,
			ConsensusHash: hash, LastResultsHash: hash, EvidenceHash: hash, ProposerAddress: hash[:20],
		},
		LastCommit: &cmttypes.Commit{Height: height - 1},
	}
	parts, err := block.MakePartSet(cmttypes.BlockPartSizeBytes)
	require.NoError(t, err)
	store.NewBlockStore(db).SaveBlock(block, parts, &cmttypes.Commit{Height: height})
}

func TestCheckConsensus(t *testing.T) {
	const height = 7
	good, bad := bytes.Repeat([]byte{0xaa}, 32), bytes.Repeat([]byte{0xbb}, 32)
	for name, tc := range map[string]struct {
		setup func(t *testing.T, state, blocks dbm.DB, hash []byte)
		from  string
	}{
		"stopped at the height": {func(t *testing.T, state, _ dbm.DB, hash []byte) {
			saveState(t, state, height, hash)
		}, "the consensus state"},
		"killed before consensus saved its state": {func(t *testing.T, state, _ dbm.DB, hash []byte) {
			saveState(t, state, height-1, []byte("older"))
			require.NoError(t, sm.NewStore(state, sm.StoreOptions{}).
				SaveFinalizeBlockResponse(height, &abci.ResponseFinalizeBlock{AppHash: hash}))
		}, "the last block result"},
		"next block stored but not applied": {func(t *testing.T, state, blocks dbm.DB, hash []byte) {
			saveState(t, state, height, []byte("must not be used"))
			saveBlock(t, blocks, height+1, hash)
		}, "the header of block 8"},
		"older height": {func(t *testing.T, state, blocks dbm.DB, hash []byte) {
			saveState(t, state, height+1, []byte("newer"))
			saveBlock(t, blocks, height+1, hash)
		}, "the header of block 8"},
	} {
		t.Run(name, func(t *testing.T) {
			state, blocks := dbm.NewMemDB(), dbm.NewMemDB()
			tc.setup(t, state, blocks, good)
			require.NoError(t, checkConsensus(state, blocks, height, good))
			require.ErrorContains(t, checkConsensus(state, blocks, height, bad), tc.from)
		})
	}

	t.Run("unknown", func(t *testing.T) {
		state, blocks := dbm.NewMemDB(), dbm.NewMemDB()
		require.ErrorContains(t, checkConsensus(state, blocks, height, good), "state is at height 0")
		saveState(t, state, height+5, good) // later, and block 8 is pruned
		require.ErrorContains(t, checkConsensus(state, blocks, height, good), "state is at height 12")
		saveState(t, state, height-1, good) // no result for the height
		require.Error(t, checkConsensus(state, blocks, height, good))
	})
}
