package app_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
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
	consensustypes "github.com/NibiruChain/nibiru/v2/x/consensus/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

func newWasmStartupApp(t *testing.T, logger log.Logger, db tmdb.DB, options sims.AppOptionsMap) (*app.NibiruApp, time.Time) {
	t.Helper()
	chain := app.NewNibiruApp(logger, db, nil, true, options)
	now := time.Now().UTC()
	genesis := chain.DefaultGenesis()
	genesis[epochs.ModuleName] = chain.AppCodec().MustMarshalJSON(epochs.DefaultGenesisFromTime(now))
	testapp.SetDefaultSudoGenesis(genesis)
	genesis, err := testapp.GenesisStateWithSingleValidator(chain.AppCodec(), genesis)
	require.NoError(t, err)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	chain.InitChain(abci.RequestInitChain{Time: now, ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: state})
	return chain, now
}

func moduleFinder(t *testing.T, home string) func([]byte) string {
	t.Helper()
	modules := filepath.Join(home, "data", "wasm", "cache", "modules")
	return func(checksum []byte) string {
		t.Helper()
		var found string
		err := filepath.WalkDir(modules, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Name() == hex.EncodeToString(checksum)+".module" {
				found = path
			}
			return err
		})
		require.NoError(t, err)
		return found
	}
}

func TestWasmStartupWarmsMissingModulesAndRestoresPins(t *testing.T) {
	home := t.TempDir()
	db := tmdb.NewMemDB()
	options := sims.AppOptionsMap{flags.FlagHome: home}
	chain, now := newWasmStartupApp(t, log.NewNopLogger(), db, options)
	ctx := testapp.NewContext(chain)
	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	keeper := wasmkeeper.NewGovPermissionKeeper(chain.WasmKeeper)
	upgradeAddr, found := chain.UpgradeKeeper.ContractAddr(ctx)
	require.True(t, found)
	upgradeInfo := chain.WasmKeeper.GetContractInfo(ctx, upgradeAddr)
	upgradeChecksum := chain.WasmKeeper.GetCodeInfo(ctx, upgradeInfo.CodeID).CodeHash
	require.NoError(t, keeper.PinCode(ctx, upgradeInfo.CodeID))
	_, err := chain.WasmKeeper.Sudo(ctx, upgradeAddr, []byte(`{"set_protocol_version":{"version":"7"}}`))
	require.NoError(t, err)
	consensusAddr, found := chain.ConsensusKeeper.ContractAddr(ctx)
	require.True(t, found)
	consensusInfo := chain.WasmKeeper.GetContractInfo(ctx, consensusAddr)
	consensusChecksum := chain.WasmKeeper.GetCodeInfo(ctx, consensusInfo.CodeID).CodeHash
	params, err := chain.ConsensusKeeper.QueryParams(ctx)
	require.NoError(t, err)
	commitWait := uint64(250)
	params.MinBlockCommitDurationMs = &commitWait
	updateParams, err := json.Marshal(consensustypes.ExecuteMsg{UpdateParams: &consensustypes.UpdateParamsMsg{Params: params}})
	require.NoError(t, err)
	root, err := chain.SudoKeeper.GetRootAddr(ctx)
	require.NoError(t, err)
	_, err = wasmkeeper.NewDefaultPermissionKeeper(chain.WasmKeeper).Execute(ctx, consensusAddr, root, updateParams, nil)
	require.NoError(t, err)

	creator := sdk.AccAddress(make([]byte, 20))
	burner, err := os.ReadFile("../x/wasm/testdata/burner.wasm")
	require.NoError(t, err)
	unrecoverableID, unrecoverableChecksum, err := keeper.Create(ctx, creator, burner, nil)
	require.NoError(t, err)
	require.NoError(t, keeper.PinCode(ctx, unrecoverableID))
	reflect, err := os.ReadFile("../x/wasm/testdata/reflect.wasm")
	require.NoError(t, err)
	pinnedID, pinnedChecksum, err := keeper.Create(ctx, creator, reflect, nil)
	require.NoError(t, err)
	require.NoError(t, keeper.PinCode(ctx, pinnedID))

	hackatom, err := os.ReadFile("../x/wasm/testdata/hackatom.wasm")
	require.NoError(t, err)
	codeID, checksum, err := keeper.Create(ctx, creator, hackatom, nil)
	require.NoError(t, err)
	init := []byte(fmt.Sprintf(`{"verifier":%q,"beneficiary":%q}`, creator.String(), creator.String()))
	address, _, err := keeper.Instantiate(ctx, codeID, creator, nil, init, "warmup test", nil)
	require.NoError(t, err)
	reader, err := os.ReadFile("testdata/ext_raw_fixture.wasm")
	require.NoError(t, err)
	readerID, _, err := keeper.Create(ctx, creator, reader, nil)
	require.NoError(t, err)
	readerAddr, _, err := keeper.Instantiate(ctx, readerID, creator, nil, []byte("{}"), "reader", nil)
	require.NoError(t, err)
	balanceQuery := []byte(fmt.Sprintf(`{"balances":{"addresses":[%q],"denom":"unibi"}}`, creator.String()))
	require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, creator, sdk.NewCoins(sdk.NewInt64Coin("unibi", 71))))
	chain.EndBlock(sdk.RequestEndBlock{Height: ctx.BlockHeight()})
	chain.Commit()
	commit := chain.LastCommitID()

	modulePath := moduleFinder(t, home)
	damaged := []byte("partial module")
	replaceArtifact := func(path string, contents []byte) {
		t.Helper()
		require.FileExists(t, path)
		// Leave any existing file mapping backed by the intact inode.
		replacement := path + ".truncated"
		require.NoError(t, os.WriteFile(replacement, contents, 0o600))
		require.NoError(t, os.Rename(replacement, path))
	}
	upgradePath := modulePath(upgradeChecksum)
	upgradeFile, err := os.Open(upgradePath)
	require.NoError(t, err)
	truncated := make([]byte, 32)
	_, readErr := io.ReadFull(upgradeFile, truncated)
	require.NoError(t, upgradeFile.Close())
	require.NoError(t, readErr)
	replaceArtifact(upgradePath, truncated)
	require.NoError(t, os.Remove(modulePath(consensusChecksum)))
	replaceArtifact(modulePath(unrecoverableChecksum), damaged)
	require.NoError(t, os.Remove(filepath.Join(home, "data", "wasm", "state", "wasm", hex.EncodeToString(unrecoverableChecksum)+".wasm")))
	replaceArtifact(modulePath(pinnedChecksum), damaged)
	require.NoError(t, os.Remove(modulePath(checksum)))
	registry := prometheus.NewRegistry()
	prevRegisterer := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = registry
	t.Cleanup(func() { prometheus.DefaultRegisterer = prevRegisterer })
	options["telemetry.enabled"] = true
	started := time.Now()
	restarted := app.NewNibiruApp(log.NewNopLogger(), db, nil, true, options)
	t.Logf("constructor with damaged x/upgrade and missing x/consensus artifacts took %s", time.Since(started))
	require.Equal(t, uint64(7), restarted.Info(abci.RequestInfo{}).AppVersion)
	wait, set := restarted.ConsensusKeeper.CommitWait()
	require.True(t, set)
	require.Equal(t, 250*time.Millisecond, wait)
	artifact, err := os.ReadFile(modulePath(upgradeChecksum))
	require.NoError(t, err)
	require.NotEqual(t, truncated, artifact, "constructor query must repair the x/upgrade artifact")
	require.FileExists(t, modulePath(consensusChecksum), "constructor query must rebuild the x/consensus artifact")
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
	require.Zero(t, readCacheMetric(elements, "pinned"))
	require.Empty(t, modulePath(checksum))
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, restarted.WarmWasmCache(canceled, home), context.Canceled)
	require.Empty(t, modulePath(checksum))
	require.NoError(t, restarted.WarmWasmCache(context.Background(), home))
	require.NotEmpty(t, modulePath(checksum))
	require.Empty(t, modulePath(unrecoverableChecksum))
	repaired, err := os.ReadFile(modulePath(pinnedChecksum))
	require.NoError(t, err)
	require.NotEqual(t, damaged, repaired)
	require.Equal(t, commit, restarted.LastCommitID())
	// Warmup restores x/upgrade, x/mint, and the recoverable reflect code.
	require.Equal(t, float64(3), readCacheMetric(elements, "pinned"))
	beforeMisses, beforeHits := readCacheMetric(misses, ""), readCacheMetric(hits, "fs")
	queryCtx := restarted.NewUncachedContext(true, cmtproto.Header{Height: commit.Version, Time: now})
	require.True(t, restarted.WasmKeeper.IsPinnedCode(queryCtx, pinnedID))
	require.True(t, restarted.WasmKeeper.IsPinnedCode(queryCtx, unrecoverableID))
	mintAddr, active := restarted.InflationKeeper.ContractAddr(queryCtx)
	require.True(t, active)
	beforePinned := readCacheMetric(hits, "pinned")
	_, err = restarted.WasmKeeper.QuerySmart(queryCtx, mintAddr, []byte(`{"state":{}}`))
	require.NoError(t, err)
	require.Equal(t, beforePinned+1, readCacheMetric(hits, "pinned"))
	response, err := restarted.WasmKeeper.QuerySmart(queryCtx, address, []byte(`{"verifier":{}}`))
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"verifier":%q}`, creator.String()), string(response))
	require.Equal(t, beforeMisses, readCacheMetric(misses, ""))
	require.Equal(t, beforeHits+1, readCacheMetric(hits, "fs"))

	after, err := restarted.WasmKeeper.QuerySmart(queryCtx, readerAddr, balanceQuery)
	require.NoError(t, err)
	require.JSONEq(t, `["71"]`, string(after))

	// An unpinned cache hit is a presence check. Leave validation to the
	// first call that actually needs the artifact.
	path := modulePath(checksum)
	replaceArtifact(path, damaged)
	require.NoError(t, restarted.WarmWasmCache(context.Background(), home))
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, damaged, contents)
	response, err = restarted.WasmKeeper.QuerySmart(queryCtx, address, []byte(`{"verifier":{}}`))
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"verifier":%q}`, creator.String()), string(response))
	contents, err = os.ReadFile(path)
	require.NoError(t, err)
	require.NotEqual(t, damaged, contents, "first real query must repair the lazy cache hit")
}

type cancelWarmupLogger struct {
	log.Logger
	cancel context.CancelFunc
}

func (l cancelWarmupLogger) With(...any) log.Logger { return l }

func (l cancelWarmupLogger) Error(msg string, _ ...any) {
	if msg == "could not warm Wasm module" {
		l.cancel()
	}
}

func TestWarmWasmCacheResumesAfterCancellation(t *testing.T) {
	home := t.TempDir()
	warmCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := cancelWarmupLogger{log.NewNopLogger(), cancel}
	chain, _ := newWasmStartupApp(t, logger, tmdb.NewMemDB(), sims.AppOptionsMap{flags.FlagHome: home})
	ctx := testapp.NewContext(chain)
	keeper := wasmkeeper.NewGovPermissionKeeper(chain.WasmKeeper)
	creator := sdk.AccAddress(make([]byte, 20))
	modulePath := moduleFinder(t, home)
	data := filepath.Join(home, "data", "wasm")
	var second string
	var modules []string
	for _, name := range []string{"burner", "reflect", "hackatom"} {
		code, err := os.ReadFile("../x/wasm/testdata/" + name + ".wasm")
		require.NoError(t, err)
		_, checksum, err := keeper.Create(ctx, creator, code, nil)
		require.NoError(t, err)
		modules = append(modules, modulePath(checksum))
		if name == "reflect" {
			second = filepath.Join(data, "state", "wasm", hex.EncodeToString(checksum)+".wasm")
		}
	}
	chain.EndBlock(sdk.RequestEndBlock{Height: ctx.BlockHeight()})
	chain.Commit()
	for _, path := range modules {
		require.NoError(t, os.Remove(path))
	}

	// A missing second source lets the logger cancel after the first rename without racing the compiler.
	require.NoError(t, os.Rename(second, second+".saved"))
	require.ErrorIs(t, chain.WarmWasmCache(warmCtx, home), context.Canceled)
	noWorkerDir := func() bool {
		dirs, err := filepath.Glob(filepath.Join(data, ".wasm-compile-*"))
		return err == nil && len(dirs) == 0
	}
	require.Eventually(t, noWorkerDir, 5*time.Second, 10*time.Millisecond)
	first, err := os.Stat(modules[0])
	require.NoError(t, err)
	require.NoFileExists(t, modules[1])
	require.NoFileExists(t, modules[2])

	require.NoError(t, os.Rename(second+".saved", second))
	require.NoError(t, chain.WarmWasmCache(context.Background(), home))
	after, err := os.Stat(modules[0])
	require.NoError(t, err)
	require.True(t, os.SameFile(first, after))
	require.Equal(t, first.ModTime(), after.ModTime())
	require.FileExists(t, modules[1])
	require.FileExists(t, modules[2])
	require.True(t, noWorkerDir())
}
