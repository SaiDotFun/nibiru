package test

import (
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// ConsensusParams returns a default set of ConsensusParams that are suitable
// for use in testing
func ConsensusParams() *types.ConsensusParams {
	c := types.DefaultConsensusParams()
	// enable vote extensions
	c.ABCI.VoteExtensionsEnableHeight = 1
	return c
}
