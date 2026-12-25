package statesync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	proxymocks "github.com/NibiruChain/nibiru/v2/bft/proxy/mocks"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/statesync/mocks"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// syncOneChunk restores a snapshot of one chunk with the given temp_dir, up to
// the call that hands the chunk to the application. onApply runs in that call.
func syncOneChunk(t *testing.T, tempDir string, onApply func()) error {
	stateProvider := &mocks.StateProvider{}
	stateProvider.On("AppHash", mock.Anything, uint64(1)).Return([]byte("app_hash"), nil)
	stateProvider.On("State", mock.Anything, uint64(1)).Return(sm.State{}, nil)
	stateProvider.On("Commit", mock.Anything, uint64(1)).Return(&types.Commit{}, nil)
	conn := &proxymocks.AppConnSnapshot{}
	conn.On("OfferSnapshot", mock.Anything, mock.Anything).
		Return(&abci.ResponseOfferSnapshot{Result: abci.ResponseOfferSnapshot_ACCEPT}, nil)
	conn.On("ApplySnapshotChunk", mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { onApply() }).
		Return(&abci.ResponseApplySnapshotChunk{Result: abci.ResponseApplySnapshotChunk_ABORT}, nil)

	cfg := config.DefaultStateSyncConfig()
	cfg.TempDir = tempDir
	r := NewReactor(*cfg, conn, nil, NopMetrics())
	s := newSyncer(r.cfg, log.NewNopLogger(), r.conn, r.connQuery, stateProvider)

	peer := simplePeer("a")
	peer.On("Send", mock.MatchedBy(func(e p2p.Envelope) bool { return e.ChannelID == ChunkChannel })).
		Run(func(mock.Arguments) {
			_, err := s.AddChunk(&chunk{Height: 1, Format: 1, Index: 0, Chunk: []byte("chunk")})
			require.NoError(t, err)
		}).Return(true)
	_, err := s.AddSnapshot(peer, &snapshot{Height: 1, Format: 1, Chunks: 1, Hash: []byte{1}})
	require.NoError(t, err)

	_, _, err = s.SyncAny(0, func() {})
	return err
}

func chunkFiles(t *testing.T, dir string) []string {
	files, err := filepath.Glob(filepath.Join(dir, "tm-statesync*", "*"))
	require.NoError(t, err)
	return files
}

func TestChunksLandInTempDir(t *testing.T) {
	for name, configured := range map[string]bool{"configured": true, "empty": false} {
		t.Run(name, func(t *testing.T) {
			system, dir := t.TempDir(), t.TempDir()
			t.Setenv("TMPDIR", system)
			tempDir, want, unused := dir, dir, system
			if !configured {
				tempDir, want, unused = "", system, dir
			}

			applied := false
			err := syncOneChunk(t, tempDir, func() {
				applied = true
				files := chunkFiles(t, want)
				require.Len(t, files, 1)
				data, err := os.ReadFile(files[0])
				require.NoError(t, err)
				require.Equal(t, "chunk", string(data))
				require.Empty(t, chunkFiles(t, unused))
			})
			require.ErrorIs(t, err, errAbort)
			require.True(t, applied)

			left, err := os.ReadDir(want)
			require.NoError(t, err)
			require.Empty(t, left)
		})
	}
}

func TestStateSyncFailsWithoutTempDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	err := syncOneChunk(t, missing, func() { t.Error("chunk applied") })
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoDirExists(t, missing)
}
