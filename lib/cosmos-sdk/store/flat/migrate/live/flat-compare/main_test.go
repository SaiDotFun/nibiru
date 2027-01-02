//go:build pebbledb

package main

import (
	"bytes"
	"context"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// writeHome writes three blocks to IAVL and the first two to the copy, whose
// second block holds copied.
func writeHome(t *testing.T, copied string) string {
	dir := t.TempDir()
	bank := types.NewKVStoreKey("bank")
	mount := func(s types.CommitMultiStore) {
		s.MountStoreWithDB(bank, types.StoreTypeIAVL, nil)
		require.NoError(t, s.LoadLatestVersion())
	}
	commit := func(s types.CommitMultiStore, height int64, value string) {
		s.GetKVStore(bank).Set([]byte("k"), []byte(value))
		s.SetCommitHeader(cmtproto.Header{Height: height})
		s.Commit()
	}

	app, err := dbm.NewPebbleDB("application", dir)
	require.NoError(t, err)
	iavl := rootmulti.NewStore(app, log.NewNopLogger())
	mount(iavl)
	commit(iavl, 1, "one")

	flat, err := dbm.NewPebbleDB("flat", dir)
	require.NoError(t, err)
	res, err := live.Import(context.Background(), app, flat, live.Options{})
	require.NoError(t, err)
	_, err = multi.Adopt(flat.DB(), res.Height, res.Timestamp)
	require.NoError(t, err)
	store := multi.NewStore(flat.DB(), log.NewNopLogger())
	mount(store)

	commit(iavl, 2, "two")
	commit(store, 2, copied)
	commit(iavl, 3, "three")
	require.NoError(t, store.Close())
	require.NoError(t, flat.Close())
	require.NoError(t, app.Close())
	return dir
}

func TestExitCodeTellsWhetherTheCopyIsEqual(t *testing.T) {
	var out bytes.Buffer
	err := run([]string{"-workers", "2", writeHome(t, "two")}, &out)
	require.NoError(t, err)
	require.Equal(t, 0, exitCode(err))
	require.Contains(t, out.String(), "comparing at 2\nequal: 1 records")

	err = run([]string{writeHome(t, "other")}, &out)
	require.ErrorContains(t, err, "bank")
	require.Equal(t, 1, exitCode(err))

	require.Equal(t, 2, exitCode(run([]string{t.TempDir()}, &out)), "no databases")
	require.Equal(t, 2, exitCode(run(nil, &out)), "no folder")
}
