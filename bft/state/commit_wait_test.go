package state

import (
	"testing"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/stretchr/testify/require"
)

func TestRestoreCommitWait(t *testing.T) {
	state := State{LastBlockHeight: 18, AppHash: []byte{12}}
	info := &abci.ResponseInfo{
		LastBlockHeight: 18, LastBlockAppHash: []byte{14},
		NextBlockCommitWait: &abci.CommitWait{Milliseconds: 30},
	}
	changed, err := state.RestoreCommitWait(info)
	require.NoError(t, err)
	require.False(t, changed)
	require.Nil(t, state.NextBlockCommitWait)

	info.LastBlockAppHash = state.AppHash
	info.NextBlockCommitWait.Milliseconds = MaxCommitWaitMilliseconds + 1
	changed, err = state.RestoreCommitWait(info)
	require.Error(t, err)
	require.False(t, changed)
	require.Nil(t, state.NextBlockCommitWait)

	info.NextBlockCommitWait.Milliseconds = 0
	changed, err = state.RestoreCommitWait(info)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, &abci.CommitWait{}, state.NextBlockCommitWait)
	info.NextBlockCommitWait.Milliseconds = 30
	require.Zero(t, state.NextBlockCommitWait.Milliseconds)
}
