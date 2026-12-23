//go:build pebbledb

package main

import (
	"bytes"
	"fmt"
	"io"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// A chain written on IAVL continues on the flat store after the command.
func TestImportedDatabaseContinuesTheChain(t *testing.T) {
	bank, empty := types.NewKVStoreKey("bank"), types.NewKVStoreKey("empty")
	mount := func(s types.CommitMultiStore) {
		s.MountStoreWithDB(bank, types.StoreTypeIAVL, nil)
		s.MountStoreWithDB(empty, types.StoreTypeIAVL, nil)
		require.NoError(t, s.LoadLatestVersion())
	}
	blockTime := func(h int64) time.Time { return time.Unix(1_700_000_000+h, 5).UTC() }

	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			dir := t.TempDir()
			db, err := dbm.NewDB("application", backend, dir)
			require.NoError(t, err)
			iavl := rootmulti.NewStore(db, log.NewNopLogger())
			mount(iavl)
			for h := int64(1); h <= 3; h++ {
				iavl.GetKVStore(bank).Set([]byte("k"), []byte{byte(h)})
				iavl.GetKVStore(bank).Set([]byte{byte(h)}, []byte{})
				iavl.SetCommitHeader(cmtproto.Header{Height: h, Time: blockTime(h)})
				iavl.Commit()
			}
			iavlHash := iavl.LastCommitID().Hash
			require.NoError(t, db.Close())
			consensus := func(appHash []byte) {
				state, err := dbm.NewDB("state", backend, dir)
				require.NoError(t, err)
				saveState(t, state, 3, appHash)
				require.NoError(t, state.Close())
				blocks, err := dbm.NewDB("blockstore", backend, dir)
				require.NoError(t, err)
				require.NoError(t, blocks.Close())
			}
			args := []string{"-source", dir, "-dest", dir, "-backend", string(backend), "-cache-mib", "8"}

			// Without the node's agreement the import stays unadopted.
			require.ErrorContains(t, run(args, io.Discard), "not adopted: open state.db")
			consensus([]byte("another chain"))
			require.ErrorContains(t, run(args, io.Discard), "not adopted: the imported IAVL app hash")
			raw, err := dbm.NewPebbleDB("flat", dir)
			require.NoError(t, err)
			latest, err := raw.Get(history.LatestKey())
			require.NoError(t, err)
			require.Nil(t, latest)
			require.NoError(t, raw.Close())
			consensus(iavlHash)

			command := func() string {
				var out bytes.Buffer
				require.NoError(t, run(args, &out))
				return out.String()
			}
			requireOutput := func(out string, flatHash []byte) {
				require.Contains(t, out, fmt.Sprintf(
					"height         3\n"+
						"IAVL app hash  %X  (app_hash in the header of block 4)\n"+
						"flat app hash  %X  (in no header; ", iavlHash, flatHash))
			}
			first := command()

			openFlat := func() (*multi.Store, func()) {
				raw, err := dbm.NewPebbleDB("flat", dir)
				require.NoError(t, err)
				s := multi.NewStore(raw.DB(), log.NewNopLogger())
				mount(s)
				return s, func() {
					require.NoError(t, s.Close())
					require.NoError(t, raw.Close())
				}
			}
			s, closeFlat := openFlat()
			adopted := s.LastCommitID()
			require.EqualValues(t, 3, adopted.Version)
			// The next header carries the source's hash, not the flat one.
			require.Equal(t, iavlHash, adopted.Hash)
			info, err := s.GetCommitInfo(3)
			require.NoError(t, err)
			flatHash := info.CommitID().Hash
			require.NotEqual(t, iavlHash, flatHash)
			requireOutput(first, flatHash)
			require.Equal(t, blockTime(3), info.Timestamp)
			require.Len(t, info.StoreInfos, 2)
			require.Equal(t, []byte{3}, s.GetKVStore(bank).Get([]byte("k")))
			require.Equal(t, []byte{}, s.GetKVStore(bank).Get([]byte{1}))
			s.GetKVStore(bank).Set([]byte("k"), []byte{4})
			s.SetCommitHeader(cmtproto.Header{Height: 4, Time: blockTime(4)})
			next := s.Commit()
			require.EqualValues(t, 4, next.Version)
			require.NotEqual(t, adopted.Hash, next.Hash)
			closeFlat()

			// A rerun reports the same commit and leaves the later one alone.
			requireOutput(command(), flatHash)
			s, closeFlat = openFlat()
			defer closeFlat()
			require.Equal(t, next, s.LastCommitID())
			require.Equal(t, []byte{4}, s.GetKVStore(bank).Get([]byte("k")))
			old, err := s.CacheMultiStoreWithVersion(3)
			require.NoError(t, err)
			require.Equal(t, []byte{3}, old.GetKVStore(bank).Get([]byte("k")))
		})
	}
}
