package app

import (
	"crypto/sha256"
	"testing"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/stretchr/testify/require"
)

func TestLegacyReplay(t *testing.T) {
	cfg := &Config{Dir: t.TempDir(), LegacyApp: true, PersistInterval: 1}
	app, err := NewApplication(cfg)
	require.NoError(t, err)
	_, err = app.InitChain(t.Context(), &abci.RequestInitChain{InitialHeight: 2, AppStateBytes: []byte(`{"b":"two"}`)})
	require.NoError(t, err)
	_, err = app.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Height: 2, Txs: [][]byte{[]byte("a=one")}})
	require.NoError(t, err)
	_, err = app.Commit(t.Context(), &abci.RequestCommit{})
	require.NoError(t, err)
	app, err = NewApplication(cfg)
	require.NoError(t, err)
	_, err = app.ProcessProposal(t.Context(), &abci.RequestProcessProposal{Height: 3})
	require.NoError(t, err)
	result, err := app.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Height: 3})
	require.NoError(t, err)
	want := sha256.Sum256([]byte("a\x00one\x00b\x00two\x00"))
	require.Equal(t, want[:], result.AppHash)
}
