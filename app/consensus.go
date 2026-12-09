package app

import (
	"time"

	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	consensustypes "github.com/NibiruChain/nibiru/v2/x/consensus/types"
)

// warmXConsensusCommitWait loads the commit wait from the latest committed
// state, so the first height after a restart already uses the chain value
// instead of config.toml. It runs after app.Load and before the node starts.
// Params need no warm-up: they are in the x/consensus store. A failure only
// costs one height of config.toml pacing, so it is logged, not fatal.
func (app *NibiruApp) warmXConsensusCommitWait() {
	height := app.LastBlockHeight()
	if height == 0 {
		return // Fresh chain: InitChainer creates the contract unset.
	}
	// Wasm needs a positive block time. The committed header time is not
	// kept by baseapp, and this read is node-local and never touches state,
	// so the wall clock is fine.
	ctx := app.NewUncachedContext(true, cmtproto.Header{
		Height: height, Time: time.Now().UTC(),
	})
	if err := app.ConsensusKeeper.WarmCommitWait(ctx); err != nil {
		app.Logger().Error(
			"could not load the x-consensus commit wait; using config.toml "+
				"timeout_commit until the next block",
			"module", consensustypes.ModuleName, "height", height, "err", err)
	}
}
