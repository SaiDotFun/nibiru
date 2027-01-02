//go:build pebbledb

package main

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

func TestBackfillCommand(t *testing.T) {
	dir := t.TempDir()
	src, err := dbm.NewPebbleDB("application", dir)
	require.NoError(t, err)
	key := types.NewKVStoreKey("bank")
	rs := rootmulti.NewStore(src, log.NewNopLogger())
	rs.SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
	rs.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	require.NoError(t, rs.LoadLatestVersion())
	for i := range 100 {
		rs.GetKVStore(key).Set([]byte("k"), []byte(fmt.Sprint(i)))
		rs.Commit()
	}
	dst, err := dbm.NewPebbleDB("flat", dir)
	require.NoError(t, err)
	_, err = live.Import(context.Background(), src, dst, live.Options{Workers: 1})
	require.NoError(t, err)
	require.NoError(t, dst.Close())

	command := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(append([]string{"-source", dir, "-dest", dir, "-cache-mib", "8"}, args...), &out)
		return out.String(), err
	}
	_, err = command()
	require.ErrorContains(t, err, "open source", "a node still holds the database")
	raw, err := src.Get([]byte("s/100"))
	require.NoError(t, err)
	var info types.CommitInfo
	require.NoError(t, info.Unmarshal(raw))
	info.StoreInfos[0].CommitId.Hash[0] ^= 1
	other, err := info.Marshal()
	require.NoError(t, err)
	require.NoError(t, src.Set([]byte("s/100"), other))
	require.NoError(t, src.Close())
	_, err = command()
	require.ErrorContains(t, err, "source's commit at height 100")

	src, err = dbm.NewPebbleDB("application", dir)
	require.NoError(t, err)
	require.NoError(t, src.Set([]byte("s/100"), raw))
	require.NoError(t, src.Close())

	_, err = command("-max-io", "-1")
	require.ErrorContains(t, err, "-max-io")
	out, err := command("-max-io", "100000")
	require.NoError(t, err)
	require.Contains(t, out, "oldest height 1: 99 records")
	out, err = command()
	require.NoError(t, err)
	require.Contains(t, out, "oldest height 1: 0 records from 0 source reads")
}
