//go:build pebbledb

package flatshadow

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
)

type countedSigner struct {
	cmttypes.PrivValidator
	calls int
}

func (s *countedSigner) SignVote(string, *tmproto.Vote) error         { s.calls++; return nil }
func (s *countedSigner) SignProposal(string, *tmproto.Proposal) error { s.calls++; return nil }

func TestComparisonBlocksSigning(t *testing.T) {
	w := new(historyWorker)
	pv := new(countedSigner)
	guard := GuardSigner(withFrozen{worker: w}, log.NewNopLogger())(pv)
	require.NoError(t, guard.SignVote("chain", &tmproto.Vote{Height: 4}))
	require.NoError(t, guard.SignProposal("chain", &tmproto.Proposal{Height: 4}))
	w.blocked.Store(true)
	require.ErrorIs(t, guard.SignVote("chain", nil), errComparisonFailed)
	require.ErrorIs(t, guard.SignProposal("chain", nil), errComparisonFailed)
	require.Equal(t, 2, pv.calls)
}

func TestComparisonFallbackAfterOwnership(t *testing.T) {
	s := Shadow{dataDir: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(s.dataDir, usedFile), nil, 0600))
	cause := errors.New("diagnostic unavailable")
	err := s.keepRefusal(cause)
	require.ErrorIs(t, err, cause)
	require.NotErrorIs(t, err, errNotMarked)
	require.FileExists(t, filepath.Join(s.dataDir, differsFile))
}
