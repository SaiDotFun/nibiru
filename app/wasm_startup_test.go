package app_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

func TestWasmStartupWarmsMissingModulesAndRestoresPins(t *testing.T) {
	home := t.TempDir()
	db := tmdb.NewMemDB()
	options := sims.AppOptionsMap{flags.FlagHome: home}
	chain := app.NewNibiruApp(log.NewNopLogger(), db, nil, true, options)
	now := time.Now().UTC()
	genesis := chain.DefaultGenesis()
	genesis[epochs.ModuleName] = chain.AppCodec().MustMarshalJSON(epochs.DefaultGenesisFromTime(now))
	testapp.SetDefaultSudoGenesis(genesis)
	genesis, err := testapp.GenesisStateWithSingleValidator(chain.AppCodec(), genesis)
	require.NoError(t, err)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	chain.InitChain(abci.RequestInitChain{Time: now, ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: state})
	ctx := testapp.NewContext(chain)
	keeper := wasmkeeper.NewGovPermissionKeeper(chain.WasmKeeper)
	creator := sdk.AccAddress(make([]byte, 20))
	reflect, err := os.ReadFile("../x/wasm/testdata/reflect.wasm")
	require.NoError(t, err)
	pinnedID, _, err := keeper.Create(ctx, creator, reflect, nil)
	require.NoError(t, err)
	require.NoError(t, keeper.PinCode(ctx, pinnedID))

	hackatom, err := os.ReadFile("../x/wasm/testdata/hackatom.wasm")
	require.NoError(t, err)
	codeID, checksum, err := keeper.Create(ctx, creator, hackatom, nil)
	require.NoError(t, err)
	init := []byte(fmt.Sprintf(`{"verifier":%q,"beneficiary":%q}`, creator.String(), creator.String()))
	address, _, err := keeper.Instantiate(ctx, codeID, creator, nil, init, "warmup test", nil)
	require.NoError(t, err)
	chain.EndBlock(sdk.RequestEndBlock{Height: ctx.BlockHeight()})
	chain.Commit()
	commit := chain.LastCommitID()

	modules := filepath.Join(home, "data", "wasm", "cache", "modules")
	require.NoError(t, os.RemoveAll(modules))
	registry := prometheus.NewRegistry()
	prevRegisterer := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = registry
	t.Cleanup(func() { prometheus.DefaultRegisterer = prevRegisterer })
	options["telemetry.enabled"] = true
	restarted := app.NewNibiruApp(log.NewNopLogger(), db, nil, true, options)
	readCacheMetric := func(name, cache string) float64 {
		t.Helper()
		metrics, err := registry.Gather()
		require.NoError(t, err)
		for _, family := range metrics {
			if family.GetName() != name {
				continue
			}
			for _, metric := range family.Metric {
				if cache == "" || (len(metric.Label) == 1 && metric.Label[0].GetValue() == cache) {
					return metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
				}
			}
		}
		t.Fatalf("metric %s for cache %q not found", name, cache)
		return 0
	}
	const elements = "wasmvm_cache_elements_total"
	const misses = "wasmvm_cache_misses_total"
	const hits = "wasmvm_cache_hits_total"
	require.Equal(t, float64(1), readCacheMetric(elements, "pinned"))
	moduleExists := func() bool {
		t.Helper()
		found := false
		err := filepath.WalkDir(modules, func(_ string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Name() == hex.EncodeToString(checksum)+".module" {
				found = true
			}
			return err
		})
		require.NoError(t, err)
		return found
	}
	require.False(t, moduleExists())
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, restarted.WarmWasmCache(canceled, home), context.Canceled)
	require.False(t, moduleExists())
	require.NoError(t, restarted.WarmWasmCache(context.Background(), home))
	require.True(t, moduleExists())
	require.Equal(t, commit, restarted.LastCommitID())
	require.Equal(t, float64(1), readCacheMetric(elements, "pinned"))
	beforeMisses, beforeHits := readCacheMetric(misses, ""), readCacheMetric(hits, "fs")
	queryCtx := restarted.NewUncachedContext(true, cmtproto.Header{Height: commit.Version, Time: now})
	response, err := restarted.WasmKeeper.QuerySmart(queryCtx, address, []byte(`{"verifier":{}}`))
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"verifier":%q}`, creator.String()), string(response))
	require.Equal(t, beforeMisses, readCacheMetric(misses, ""))
	require.Equal(t, beforeHits+1, readCacheMetric(hits, "fs"))
}
