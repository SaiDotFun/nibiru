//go:build pebbledb

package server

import (
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// A node that was not told to switch at height 5 runs that block on IAVL. One
// rollback without --hard lets it switch at 5 after all, with the same hash of
// block 5 as a node that switched in time.
func TestRollbackAfterAMissedSwitch(t *testing.T) {
	const switchAt = 5
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	ctx.Viper.Set("app-db-backend", string(dbm.PebbleDBBackend))
	ctx.Viper.Set("home", ctx.Config.RootDir)
	data := filepath.Join(ctx.Config.RootDir, "data")
	openApp := func() (dbm.DB, error) { return dbm.NewDB("application", dbm.PebbleDBBackend, data) }
	db, err := openApp()
	require.NoError(t, err)
	hashes := newAnyApp(ctx.Logger, db, nil, ctx.Viper).(flatApp).run(switchAt)
	require.NoError(t, db.Close())
	writeConsensus(t, ctx, hashes, switchAt, 0)

	_, err = flatshadow.ChooseStore(t.Context(), data, switchAt, false, openApp, ctx.Logger)
	require.ErrorIs(t, err, flatswitch.ErrPassed)
	require.ErrorContains(t, err, "nibid rollback")

	cmd := rollbackCmd(StartOptions{AppCreator: func(
		logger log.Logger, opened dbm.DB, w io.Writer, opts types.AppOptions,
	) types.Application {
		db = opened // the command leaves it open until the process ends
		return newAnyApp(logger, opened, w, opts)
	}})
	cmd.SetContext(context.WithValue(t.Context(), sdkserver.ServerContextKey, ctx))
	require.NoError(t, cmd.RunE(cmd, nil))
	require.NoError(t, db.Close())

	flat, err := flatshadow.ChooseStore(t.Context(), data, switchAt, false, openApp, ctx.Logger)
	require.NoError(t, err)
	require.True(t, flat)
	require.Equal(t, [3]int64{switchAt - 1, switchAt - 1, switchAt}, heights(t, ctx), "block 5 is still there to run again")
	require.Equal(t, firstFlatBlock(t, switchedNode(t)), firstFlatBlock(t, ctx))
}

// firstFlatBlock runs block 5 on the flat store of a stopped node.
func firstFlatBlock(t *testing.T, ctx *sdkserver.Context) []byte {
	db, err := flatshadow.OpenStore(filepath.Join(ctx.Config.RootDir, "data"), false, ctx.Logger)
	require.NoError(t, err)
	a := newFlatApp(ctx.Logger, db, nil, nil).(flatApp)
	header := tmproto.Header{Height: 5, Time: time.Unix(5, 0).UTC()}
	a.base.BeginBlock(sdk.RequestBeginBlock{Header: header})
	a.base.NewContext(false, header).KVStore(a.key).Set([]byte("height"), []byte{5})
	a.base.Commit()
	id := a.base.LastCommitID()
	require.EqualValues(t, 5, id.Version)
	closeStore, err := flatshadow.CloseStore(a)
	require.NoError(t, err)
	require.NoError(t, closeStore())
	require.NoError(t, db.Close())
	return id.Hash
}
