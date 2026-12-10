package consensus

import (
	"testing"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/stretchr/testify/require"
)

func TestNextHeightStartTime(t *testing.T) {
	config := cfg.DefaultConsensusConfig()
	config.TimeoutCommit = time.Second
	cs := &State{config: config}
	decision := time.Unix(101, 0)
	require.Equal(t, decision.Add(time.Second), cs.nextHeightStartTime(decision, nil))
	require.Equal(t, decision, cs.nextHeightStartTime(decision, &abci.CommitWait{}))
	require.Equal(t, decision.Add(400*time.Millisecond),
		cs.nextHeightStartTime(decision, &abci.CommitWait{Milliseconds: 400}))
}
