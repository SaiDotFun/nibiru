//go:build pebbledb

package main_test

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	svrcmd "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/cmd"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	nibid "github.com/NibiruChain/nibiru/v2/x/cli"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// exportHome writes a home directory for the export command.
func exportHome(t *testing.T) (home, data string) {
	home = t.TempDir()
	data = filepath.Join(home, "data")
	for _, dir := range []string{data, filepath.Join(home, "config")} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	doc := &cmttypes.GenesisDoc{ChainID: "nibiru-localnet-0", GenesisTime: time.Unix(1, 0).UTC()}
	require.NoError(t, doc.SaveAs(filepath.Join(home, "config", "genesis.json")))
	backend := []byte("app-db-backend = \"pebbledb\"\n")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config", "app.toml"), backend, 0o600))
	return home, data
}

// export runs the real command and returns the genesis file it writes.
func export(t *testing.T, home string, args ...string) (string, error) {
	out := filepath.Join(t.TempDir(), "genesis.json")
	root, _ := nibid.NewRootCmdNamed("nibid")
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{"export", "--home", home, "--output-document", out}, args...))
	if err := svrcmd.Execute(root, "", app.DefaultNodeHome); err != nil {
		return "", err
	}
	genesis, err := os.ReadFile(out)
	require.NoError(t, err)
	return string(genesis), nil
}

func commitBlocks(t *testing.T, a *app.NibiruApp, start time.Time, from, to int64) {
	server := a.ABCIServer()
	hash := func(height int64) []byte {
		return binary.BigEndian.AppendUint64(make([]byte, 24), uint64(height))
	}
	for h := from; h <= to; h++ {
		// Hour-long blocks make the epoch hooks, and so mint, write too.
		blockTime := start.Add(time.Duration(h) * time.Hour)
		_, err := server.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{
			Height: h, Time: blockTime, Hash: hash(h),
			Header: &tmproto.Header{
				Height: h, Time: blockTime, AppHash: a.LastCommitID().Hash,
				LastBlockId: tmproto.BlockID{Hash: hash(h - 1)},
			},
		})
		require.NoError(t, err)
		_, err = server.Commit(t.Context(), &abci.RequestCommit{})
		require.NoError(t, err)
	}
}

// A node that moved to the flat store at height 3 exports the same genesis at
// every height as one that ran the same blocks on IAVL.
func TestExportOnTheFlatStore(t *testing.T) {
	const imported, tip = 3, 5
	logger := log.NewNopLogger()
	_, genesis := testapp.NewNibiruTestApp(app.GenesisState{})
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	start := time.Now().UTC()

	iavlHome, iavlData := exportHome(t)
	iavlDB, err := dbm.NewDB("application", dbm.PebbleDBBackend, iavlData)
	require.NoError(t, err)
	iavl := app.NewNibiruApp(logger, iavlDB, nil, true, sims.AppOptionsMap{flags.FlagHome: iavlHome})
	iavl.InitChain(abci.RequestInitChain{Time: start, ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: state})
	commitBlocks(t, iavl, start, 1, tip)

	flatHome, flatData := exportHome(t)
	require.NoError(t, os.CopyFS(filepath.Join(flatData, "wasm"), os.DirFS(filepath.Join(iavlData, "wasm"))))
	flatDB, err := dbm.NewDB("flat", dbm.PebbleDBBackend, flatData)
	require.NoError(t, err)
	_, err = live.Import(t.Context(), iavlDB, flatDB, live.Options{Height: imported})
	require.NoError(t, err)
	raw := flatDB.(*dbm.PebbleDB).DB()
	_, err = multi.Adopt(raw, imported, start.Add(imported*time.Hour))
	require.NoError(t, err)
	require.NoError(t, flatDB.Close())

	flatDB, err = flatshadow.OpenStore(flatData, false, logger)
	require.NoError(t, err)
	option, err := flatshadow.StoreOption(flatDB, logger)
	require.NoError(t, err)
	flat := app.NewNibiruApp(logger, flatDB, nil, true, sims.AppOptionsMap{flags.FlagHome: flatHome}, option)
	commitBlocks(t, flat, start, imported+1, tip)
	closeStore, err := flatshadow.CloseStore(flat)
	require.NoError(t, err)
	require.NoError(t, closeStore())
	require.NoError(t, flatDB.Close())
	require.NoError(t, iavlDB.Close())

	want := map[int64]string{}
	seen := map[string]bool{}
	for h := int64(1); h <= tip; h++ {
		want[h], err = export(t, iavlHome, "--height", strconv.FormatInt(h, 10))
		require.NoError(t, err)
		seen[want[h]] = true
	}
	require.Len(t, seen, tip, "every height exports something else")
	requireSame := func(from int64) {
		for h := from; h <= tip; h++ {
			got, err := export(t, flatHome, "--height", strconv.FormatInt(h, 10))
			require.NoError(t, err)
			require.Equal(t, want[h], got, "height %d", h)
		}
		got, err := export(t, flatHome)
		require.NoError(t, err)
		require.Equal(t, want[tip], got, "latest height")
	}

	requireSame(imported)
	_, err = export(t, flatHome, "--height", "2")
	require.ErrorContains(t, err, "outside retained history")
	_, err = export(t, flatHome, "--height", "6")
	require.Error(t, err)
	wantZero, err := export(t, iavlHome, "--height", "4", "--for-zero-height")
	require.NoError(t, err)
	gotZero, err := export(t, flatHome, "--height", "4", "--for-zero-height")
	require.NoError(t, err)
	require.Equal(t, wantZero, gotZero)

	source, err := dbm.NewDB("application", dbm.PebbleDBBackend, iavlData)
	require.NoError(t, err)
	flatDB, err = dbm.NewDB("flat", dbm.PebbleDBBackend, flatData)
	require.NoError(t, err)
	require.NoError(t, backfill.Run(t.Context(), backfill.Config{
		Source: source, Dest: flatDB.(*dbm.PebbleDB).DB(),
	}))
	require.NoError(t, flatDB.Close())
	require.NoError(t, source.Close())
	requireSame(1)
	require.NoDirExists(t, filepath.Join(flatData, "application.db"))
}
