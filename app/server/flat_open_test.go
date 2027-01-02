//go:build pebbledb

package server

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

func TestStartRefusesTheOldDatabaseAfterTheSwitch(t *testing.T) {
	home := t.TempDir()
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(home)
	data := filepath.Join(home, "data")
	ctx.Config.StateSync.Enable = true // allows an empty flat store
	ctx.Viper.Set(flatshadow.StoreFlag, true)
	db, err := openAppDB(ctx, home)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	ctx.Viper.Set(flatshadow.StoreFlag, false)
	_, err = openAppDB(ctx, home)
	require.ErrorContains(t, err, "start it with --flat-store")
	require.NoDirExists(t, filepath.Join(data, "application.db"))
}
