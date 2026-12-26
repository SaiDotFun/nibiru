package server

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	tmcmd "github.com/NibiruChain/nibiru/v2/bft/cmd/nibiru-bft/commands"
	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	cmtos "github.com/NibiruChain/nibiru/v2/bft/libs/os"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
)

// onFlatStore runs flat instead of cmd on a node whose state is in
// data/flat.db. There application.db, which cmd opens, is out of date.
func onFlatStore(cmd *cobra.Command, flat func(cmd *cobra.Command, dataDir string) error) *cobra.Command {
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		dataDir := filepath.Join(sdkserver.GetServerContextFromCmd(cmd).Config.RootDir, "data")
		if owns, err := flatshadow.OwnsStore(dataDir); err != nil {
			return err
		} else if owns {
			return flat(cmd, dataDir)
		}
		return run(cmd, args)
	}
	return cmd
}

// RefuseFlatStore makes a command that opens data/application.db fail on a node
// that runs on the flat store, before it opens anything.
func RefuseFlatStore(cmd *cobra.Command) *cobra.Command {
	run := cmd.RunE
	return onFlatStore(cmd, func(cmd *cobra.Command, dataDir string) error {
		if cmd.Name() == "bootstrap-state" {
			// It reads the application's height only if none is given.
			if height, err := cmd.Flags().GetInt64("height"); err == nil && height != 0 {
				return run(cmd, nil)
			}
		}
		return fmt.Errorf("%s does not support the flat store yet: this node's state is in %s, "+
			"and application.db stops at the last IAVL block",
			cmd.Name(), filepath.Join(dataDir, "flat.db"))
	})
}

// rollbackCmd is the SDK's rollback, which also works on the flat store.
func rollbackCmd(opts StartOptions) *cobra.Command {
	cmd := sdkserver.NewRollbackCmd(opts.AppCreator, opts.DefaultNodeHome)
	cmd.Long += `
On the flat store the application rolls back before consensus. If the command is
interrupted, run it again before you start the node.
`
	return onFlatStore(cmd, func(cmd *cobra.Command, dataDir string) error {
		removeBlock, err := cmd.Flags().GetBool("hard")
		if err != nil {
			return err
		}
		return rollbackFlat(sdkserver.GetServerContextFromCmd(cmd), opts.AppCreator, dataDir, removeBlock)
	})
}

// rollbackFlat undoes the last block in the application and then in consensus.
// In this order a height that the store refuses, such as one below the last
// IAVL block, changes nothing, and an interrupted rollback can be run again.
func rollbackFlat(
	ctx *sdkserver.Context, newApp types.AppCreator, dataDir string, removeBlock bool,
) (err error) {
	target, err := rollbackTarget(ctx.Config)
	if err != nil {
		return fmt.Errorf("nothing was rolled back: %w", err)
	}
	if err := rollbackFlatApp(ctx, newApp, dataDir, target); err != nil {
		return fmt.Errorf("nothing was rolled back in consensus; application to height %d: %w", target, err)
	}
	height, hash, err := tmcmd.RollbackState(ctx.Config, removeBlock)
	if err != nil {
		return fmt.Errorf("the application is at height %d, but consensus failed to roll back; "+
			"run the command again: %w", target, err)
	}
	fmt.Printf("Rolled back state to height %d and hash %X\n", height, hash)
	return nil
}

func rollbackFlatApp(
	ctx *sdkserver.Context, newApp types.AppCreator, dataDir string, target int64,
) (err error) {
	db, err := flatshadow.OpenStore(dataDir, false, ctx.Logger)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if pending, err := flatshadow.AwaitingFirstBlock(db); err != nil {
		return err
	} else if pending {
		return errors.New("cannot roll back an imported store before the first flat block commits")
	}
	ctx.Viper.Set(flatshadow.StoreFlag, true) // newApp chooses the store by it
	app := newApp(ctx.Logger, db, nil, ctx.Viper)
	closeStore, err := flatshadow.CloseStore(app)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeStore()) }()
	return app.CommitMultiStore().RollbackToVersion(target)
}

// rollbackTarget is the height that tmcmd.RollbackState will return. It fails if
// that function would, because by then the application has been rolled back. For
// example, bootstrap-state leaves a height without its blocks.
func rollbackTarget(cfg *cmtcfg.Config) (height int64, err error) {
	for _, name := range []string{"blockstore", "state"} {
		if !cmtos.FileExists(filepath.Join(cfg.DBDir(), name+".db")) {
			return 0, fmt.Errorf("no %s found in %s", name, cfg.DBDir())
		}
	}
	blockDB, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "blockstore", Config: cfg})
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, blockDB.Close()) }()
	stateDB, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "state", Config: cfg})
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, stateDB.Close()) }()
	blocks, states := store.NewBlockStore(blockDB), sm.NewStore(stateDB, sm.StoreOptions{})
	state, err := states.Load()
	if err != nil {
		return 0, err
	}
	last := state.LastBlockHeight
	switch {
	case state.IsEmpty():
		return 0, errors.New("no consensus state found")
	case blocks.Height() == last+1:
		return last, nil // the last block was never finished
	case blocks.Height() != last:
		return 0, fmt.Errorf("consensus state is at height %d, the block store at %d", last, blocks.Height())
	}
	for _, height := range []int64{last - 1, last} {
		if blocks.LoadBlockMeta(height) == nil {
			return 0, fmt.Errorf("block at height %d not found", height)
		}
	}
	if _, err := states.LoadValidators(last - 1); err != nil {
		return 0, err
	}
	if _, err := states.LoadConsensusParams(last); err != nil {
		return 0, err
	}
	return last - 1, nil
}

// BFT stores U before applying it. Only the result or progress past that
// point distinguishes a repair from the first handoff in an unmarked folder.
func firstFlatImport(cfg *cmtcfg.Config, u int64) (direct bool, err error) {
	db, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "blockstore", Config: cfg})
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	blocks, err := store.ReadBlockStoreState(db)
	if err != nil || blocks.Height > u {
		return false, err
	}
	stateDB, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "state", Config: cfg})
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, stateDB.Close()) }()
	state, err := sm.NewStore(stateDB, sm.StoreOptions{}).Load()
	if err != nil || state.IsEmpty() || state.LastBlockHeight >= u {
		return false, err
	}
	saved, err := sm.HasFinalizeBlockResponse(stateDB, u)
	return !saved, err
}

// When U is already stored, its header names the only acceptable source.
// Check before writing the switch or moving an existing database.
func checkImportSource(cfg *cmtcfg.Config, chainID string, height int64, hash []byte) (err error) {
	if _, err := os.Stat(filepath.Join(cfg.DBDir(), "blockstore.db")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	db, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "blockstore", Config: cfg})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	blocks, err := store.OpenBlockStore(db)
	if err != nil {
		return err
	}
	if blocks.Height() < height || blocks.Base() > height {
		return nil
	}
	block, err := blocks.ReadBlock(height)
	if err != nil {
		return err
	}
	if block == nil || block.ChainID != chainID || block.Height != height || len(hash) == 0 || !bytes.Equal(block.AppHash, hash) {
		return fmt.Errorf("%w: upgrade block %d does not bind the retained IAVL root", flatshadow.ErrCommitMismatch, height)
	}
	return nil
}

// LoadLastFinalizeBlockResponse uses untyped errors for a missing result
// and a different height. Keep database errors distinct so they can be retried.
type resultReader struct {
	dbm.DB
	readErr error
}

func (r *resultReader) Get(key []byte) ([]byte, error) {
	value, err := r.DB.Get(key)
	r.readErr = err
	return value, err
}

// A lagging store needs both a matching successor hash and the block
// itself. Pruning can leave the header behind for evidence.
func consensusTip(cfg *cmtcfg.Config, chainID string, flatHeight int64, flatHash []byte) (height int64, hash []byte, err error) {
	if !cmtos.FileExists(filepath.Join(cfg.DBDir(), "state.db")) {
		return 0, nil, nil
	}
	db, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "state", Config: cfg})
	if err != nil {
		return 0, nil, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	reader := &resultReader{DB: db}
	states := sm.NewStore(reader, sm.StoreOptions{})
	state, err := states.Load()
	if err != nil {
		return 0, nil, err
	}
	// An apparently empty state sync only needs to know if consensus
	// has already committed a height, even before the first local block.
	if flatHeight == 0 && state.IsEmpty() {
		return 0, nil, nil
	}
	if state.ChainID != chainID {
		return 0, nil, fmt.Errorf("unexpected consensus chain %q", state.ChainID)
	}
	height = state.LastBlockHeight
	if flatHeight == 0 {
		return height, state.AppHash, nil
	}
	if flatHeight > height {
		// Before the first flat block the import names the IAVL commit.
		// checkFlatReplay checks it when consensus is one block behind.
		if len(flatHash) == 0 {
			return 0, nil, nil
		}
		if flatHeight != height+1 {
			return 0, nil, fmt.Errorf("%w: flat height %d is ahead of consensus at %d", flatshadow.ErrCommitMismatch, flatHeight, height)
		}
		// Commit can finish before consensus saves its new state.
		response, err := states.LoadLastFinalizeBlockResponse(flatHeight)
		if reader.readErr != nil {
			return 0, nil, reader.readErr
		}
		if err != nil {
			return 0, nil, fmt.Errorf("%w: load saved block result at %d: %w", flatshadow.ErrCommitMismatch, flatHeight, err)
		}
		if len(response.AppHash) == 0 || !bytes.Equal(response.AppHash, flatHash) {
			return 0, nil, fmt.Errorf("%w: flat commit differs from saved block result at %d", flatshadow.ErrCommitMismatch, flatHeight)
		}
		return 0, nil, nil
	}
	if flatHeight == height && (len(flatHash) == 0 || bytes.Equal(flatHash, state.AppHash)) {
		return 0, nil, nil
	}

	if !cmtos.FileExists(filepath.Join(cfg.DBDir(), "blockstore.db")) {
		return 0, nil, fmt.Errorf("missing blocks at consensus height %d", height)
	}
	blockDB, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "blockstore", Config: cfg})
	if err != nil {
		return 0, nil, err
	}
	defer func() { err = errors.Join(err, blockDB.Close()) }()
	blocks, err := store.OpenBlockStore(blockDB)
	if err != nil {
		return 0, nil, err
	}
	if flatHeight < height && len(flatHash) > 0 && flatHeight+1 >= blocks.Base() {
		next, err := blocks.ReadBlockMeta(flatHeight + 1)
		if err != nil {
			return 0, nil, err
		}
		if next == nil || next.Header.ChainID != chainID || next.Header.Height != flatHeight+1 {
			return 0, nil, fmt.Errorf("missing or invalid consensus block %d", flatHeight+1)
		}
		if bytes.Equal(next.Header.AppHash, flatHash) {
			return 0, nil, nil
		}
	}
	if blocks.Height() != height {
		next, err := blocks.ReadBlockMeta(height + 1)
		if err != nil {
			return 0, nil, err
		}
		if blocks.Height() != height+1 || next == nil || next.Header.ChainID != chainID || next.Header.Height != height+1 ||
			!next.Header.LastBlockID.Equals(state.LastBlockID) || !bytes.Equal(next.Header.AppHash, state.AppHash) {
			return 0, nil, fmt.Errorf("block store disagrees with consensus at %d", height)
		}
	}
	if len(state.AppHash) == 0 {
		return 0, nil, fmt.Errorf("missing consensus hash at %d", height)
	}
	return height, state.AppHash, nil
}

// checkFlatReplay verifies the local block range before isolating a damaged
// active store. Consensus still verifies app hashes during the handshake.
func checkFlatReplay(cfg *cmtcfg.Config, chainID string, first int64, before, stale []byte, parent func() (tmproto.Header, error)) (err error) {
	if !cmtos.FileExists(filepath.Join(cfg.DBDir(), "state.db")) {
		return fmt.Errorf("missing state for recovery at %d", first)
	}
	stateDB, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "state", Config: cfg})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stateDB.Close()) }()
	reader := &resultReader{DB: stateDB}
	states := sm.NewStore(reader, sm.StoreOptions{})
	state, err := states.Load()
	if err != nil {
		return err
	}
	if state.ChainID != chainID {
		return fmt.Errorf("unexpected replay chain %q", state.ChainID)
	}
	// After Commit but before the state save, the last FinalizeBlock
	// response binds the extra IAVL commit used as the import source.
	if before != nil && first == state.LastBlockHeight+2 {
		response, err := states.LoadLastFinalizeBlockResponse(first - 1)
		if err != nil {
			return err
		}
		if len(response.AppHash) == 0 || !bytes.Equal(response.AppHash, before) {
			return fmt.Errorf("IAVL commit differs from saved FinalizeBlock at %d", first-1)
		}
		return nil
	}
	// Only a saved result for U can require repair. Leave an interrupted
	// U-1 commit and a snapshot with no blocks to the normal handshake.
	// A damaged active store (before == nil) still needs the entire range.
	if before != nil && state.LastBlockHeight != first {
		return nil
	}
	if !cmtos.FileExists(filepath.Join(cfg.DBDir(), "blockstore.db")) {
		return fmt.Errorf("missing blockstore for recovery at %d", first)
	}
	blockDB, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "blockstore", Config: cfg})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, blockDB.Close()) }()
	blocks, err := store.OpenBlockStore(blockDB)
	if err != nil {
		return err
	}
	last := blocks.Height()
	if before == nil && parent != nil && len(stale) != 0 && last == first-1 && !state.IsEmpty() {
		// A saved result proves U ran even if the block store was
		// replaced and consensus still names U-1.
		// The indexed write can precede the crash-recovery record.
		_, resultErr := states.LoadLastFinalizeBlockResponse(first)
		if reader.readErr != nil {
			return reader.readErr
		}
		if resultErr != nil {
			_, resultErr = states.LoadFinalizeBlockResponse(first)
		}
		if resultErr == nil {
			return fmt.Errorf("saved result for missing upgrade block %d", first)
		}
		if !errors.Is(resultErr, sm.ErrNoABCIResponsesForHeight{Height: first}) {
			return resultErr
		}
		// A halt at U-1 may interrupt the consensus save after the app
		// committed. Only the saved result can then bind the extra commit.
		block, err := blocks.ReadBlock(last)
		if err != nil {
			return err
		}
		if block == nil || block.ChainID != chainID || block.Height != last {
			return fmt.Errorf("missing or invalid predecessor block %d", last)
		}
		if state.LastBlockHeight == last && bytes.Equal(block.Hash(), state.LastBlockID.Hash) && bytes.Equal(state.AppHash, stale) {
			return nil
		}
		if state.LastBlockHeight == last-1 && block.LastBlockID.Equals(state.LastBlockID) && bytes.Equal(block.AppHash, state.AppHash) {
			response, err := states.LoadLastFinalizeBlockResponse(last)
			if err != nil {
				return err
			}
			if bytes.Equal(response.AppHash, stale) {
				return nil
			}
		}
		return fmt.Errorf("consensus does not confirm retained IAVL at %d", last)
	}
	if first < blocks.Base() {
		return fmt.Errorf("replay from %d unavailable with blocks %d..%d: join the chain again by state sync and keep priv_validator_state.json", first, blocks.Base(), last)
	}
	if state.IsEmpty() || last < first || last < state.LastBlockHeight || last > state.LastBlockHeight+1 {
		return fmt.Errorf("replay from %d unavailable with blocks %d..%d and state %d", first, blocks.Base(), last, state.LastBlockHeight)
	}
	for h := first; h <= last; h++ {
		block, err := blocks.ReadBlock(h)
		if err != nil {
			return err
		}
		if block == nil {
			return fmt.Errorf("missing replay block %d", h)
		}
	}
	if before == nil {
		// Only the tip lacks a successor binding its result. If it touched
		// a bad imported record, replay it through consensus to save the
		// corrected result. A cut after this write leaves it pending already.
		marked, err := flatshadow.ComparisonMarked(filepath.Join(cfg.RootDir, "data"))
		if err != nil || !marked || state.LastBlockHeight != last {
			return err
		}
		tip, err := blocks.ReadBlockMeta(last)
		if err != nil {
			return err
		}
		if tip == nil {
			return fmt.Errorf("missing tip metadata at %d", last)
		}
		return restorePendingUpgrade(blocks, states, state, last, tip.Header.AppHash, state.AppHash, parent)
	}
	if stale == nil {
		// The retained source ends before U. A saved successor binds
		// the result at U, which normal replay checks against the app.
		if last > first {
			return nil
		}
		// Only the U-1 IAVL state remains. Require the locally persisted
		// response to corroborate the state before making U pending.
		response, err := states.LoadLastFinalizeBlockResponse(first)
		if err != nil {
			return err
		}
		stale = response.AppHash
	} else if !bytes.Equal(state.AppHash, stale) {
		// A rejoined node can already have the flat result at U. BFT
		// checks it against the real replay after rebuilding the store.
		return nil
	}
	return restorePendingUpgrade(blocks, states, state, first, before, stale, parent)
}

// U carries the agreed U-1 root. If the predecessor saved the IAVL result
// for U locally, restore the pending-block state without touching the block,
// its commit or the signer. Never roll back across an agreed successor.
func restorePendingUpgrade(blocks *store.BlockStore, states sm.Store, state sm.State, height int64, before, stale []byte, parentHeader func() (tmproto.Header, error)) error {
	if blocks.Height() != height || len(before) == 0 || len(stale) == 0 {
		return fmt.Errorf("cannot restore pending upgrade %d with block tip %d", height, blocks.Height())
	}
	meta, err := blocks.ReadBlockMeta(height)
	if err != nil {
		return err
	}
	if meta == nil || meta.Header.ChainID != state.ChainID || !bytes.Equal(meta.Header.AppHash, before) {
		return fmt.Errorf("%w: upgrade block %d does not bind the retained IAVL root", flatshadow.ErrCommitMismatch, height)
	}
	if state.LastBlockHeight == height-1 && state.LastBlockID.Equals(meta.Header.LastBlockID) && bytes.Equal(state.AppHash, before) {
		return nil
	}
	if state.LastBlockHeight != height || !state.LastBlockID.Equals(meta.BlockID) || !bytes.Equal(state.AppHash, stale) {
		return fmt.Errorf("consensus state does not match the IAVL result at %d", height)
	}
	parent, err := blocks.ReadBlockMeta(height - 1)
	if err != nil {
		return err
	}
	if parent == nil && parentHeader != nil {
		// A node that joined from a snapshot at U-1 never stored that block.
		if parent, err = retainedParent(meta, parentHeader); err != nil {
			return fmt.Errorf("missing parent for upgrade %d: %w", height, err)
		}
	}
	if parent == nil || !parent.BlockID.Equals(meta.Header.LastBlockID) {
		return fmt.Errorf("missing matching parent for upgrade %d", height)
	}
	h, hash, err := sm.Rollback(withParent{blocks, parent, meta}, states, false)
	if err != nil {
		return err
	}
	if h != height-1 || !bytes.Equal(hash, before) {
		return fmt.Errorf("unexpected replay base for upgrade %d", height)
	}
	return nil
}

// retainedParent builds the metadata that a rollback needs of the block before
// child. The block ID in child covers every field of the header.
func retainedParent(child *cmttypes.BlockMeta, read func() (tmproto.Header, error)) (*cmttypes.BlockMeta, error) {
	raw, err := read()
	if err != nil {
		return nil, err
	}
	header, err := cmttypes.HeaderFromProto(&raw)
	if err != nil {
		return nil, err
	}
	id := child.Header.LastBlockID
	if !id.IsComplete() || header.Height != child.Header.Height-1 || !bytes.Equal(header.Hash(), id.Hash) {
		return nil, fmt.Errorf("retained header at %d does not match the parent of upgrade block %d", header.Height, child.Header.Height)
	}
	return &cmttypes.BlockMeta{BlockID: id, Header: header}, nil
}

// withParent serves a verified parent that the block store may lack.
type withParent struct {
	*store.BlockStore
	parent, child *cmttypes.BlockMeta
}

func (b withParent) LoadBlockMeta(height int64) *cmttypes.BlockMeta {
	if height == b.parent.Header.Height {
		return b.parent
	}
	if height == b.child.Header.Height {
		return b.child
	}
	return nil
}
