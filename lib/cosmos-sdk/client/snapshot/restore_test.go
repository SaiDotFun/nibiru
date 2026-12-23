package snapshot_test

import (
	"context"
	"io"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/snapshot"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
)

// hashStore records the app hash that a restore was asked to verify.
type hashStore struct{ got []byte }

func (s *hashStore) Snapshot(uint64, protoio.Writer) error { return nil }
func (s *hashStore) PruneSnapshotHeight(int64)             {}
func (s *hashStore) SetSnapshotInterval(uint64)            {}
func (s *hashStore) SnapshotFormat() uint32                { return 4 }
func (s *hashStore) FinishRestore() error                  { return nil }

func (s *hashStore) Restore(uint64, uint32, protoio.Reader) (snapshottypes.SnapshotItem, error) {
	panic("unverified restore")
}

func (s *hashStore) RestoreVerified(
	_ uint64, appHash []byte, _ string, _ protoio.Reader,
) (snapshottypes.SnapshotItem, error) {
	s.got = appHash
	return snapshottypes.SnapshotItem{}, nil
}

type snapshotApp struct {
	servertypes.Application
	manager *snapshots.Manager
}

func (a snapshotApp) SnapshotManager() *snapshots.Manager { return a.manager }

func TestRestorePassesTheAppHash(t *testing.T) {
	store := &hashStore{}
	snapshotStore, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
	require.NoError(t, err)
	manager := snapshots.NewManager(snapshotStore, snapshottypes.NewSnapshotOptions(1, 1),
		store, nil, log.NewNopLogger())
	_, err = manager.Create(7)
	require.NoError(t, err)

	restore := func(args ...string) error {
		cmd := snapshot.RestoreSnapshotCmd(func(log.Logger, dbm.DB, io.Writer, servertypes.AppOptions) servertypes.Application {
			return snapshotApp{manager: manager}
		})
		ctx := server.NewDefaultContext()
		ctx.Config.SetRoot(t.TempDir())
		cmd.SetContext(context.WithValue(context.Background(), server.ServerContextKey, ctx))
		cmd.SetArgs(append([]string{"7", "4"}, args...))
		cmd.SilenceUsage = true
		return cmd.Execute()
	}
	require.ErrorContains(t, restore(), "trusted app hash")
	require.ErrorContains(t, restore("--app-hash", "xyz"), "--app-hash")
	require.Nil(t, store.got)
	require.NoError(t, restore("--app-hash", "0A0b"))
	require.Equal(t, []byte{10, 11}, store.got)
}
