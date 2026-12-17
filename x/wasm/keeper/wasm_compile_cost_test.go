//go:build wasmbench && cgo && linux

package keeper_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wasmbench"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func TestWasmKeeperCompileCost(t *testing.T) {
	targetPath := os.Getenv("WASM_COMPILE_COST_INPUT")
	if targetPath == "" {
		t.Skip("set WASM_COMPILE_COST_INPUT to the migration target")
	}
	wasmbench.CheckLibrary(t)
	target, err := os.ReadFile(targetPath)
	require.NoError(t, err)
	previous, err := os.ReadFile(os.Getenv("WASM_COMPILE_COST_PREVIOUS"))
	require.NoError(t, err)
	require.NotEqual(t, sha256.Sum256(previous), sha256.Sum256(target))
	oracle, err := os.ReadFile(os.Getenv("WASM_COMPILE_COST_ORACLE"))
	require.NoError(t, err)
	t.Chdir(t.TempDir())

	chain, ctx := testapp.NewNibiruTestAppAndContext()
	owner := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	store := func(wasm []byte, timed bool) uint64 {
		t.Helper()
		msg := &wasmtypes.MsgStoreCode{Sender: owner.String(), WASMByteCode: wasm}
		handler := chain.MsgServiceRouter().Handler(msg)
		startGas := ctx.GasMeter().GasConsumed()
		var loadBefore, loadAfter float64
		if timed {
			loadBefore = wasmbench.Load1(t)
		}
		start := time.Now()
		result, err := handler(ctx, msg)
		elapsed := time.Since(start)
		if timed {
			loadAfter = wasmbench.Load1(t)
		}
		gas := ctx.GasMeter().GasConsumed() - startGas
		require.NoError(t, err)
		var response wasmtypes.MsgStoreCodeResponse
		require.NoError(t, chain.AppCodec().Unmarshal(result.Data, &response))
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(wasm)), fmt.Sprintf("%x", response.Checksum))
		if timed {
			logKeeperCompileCost(t, "keeper_store_code", wasm, result, elapsed, gas, loadBefore, loadAfter)
		}
		return response.CodeID
	}
	oracleAddress := instantiatePulseArtifact(t, chain, ctx, owner, store(oracle, false),
		map[string]any{"owner": owner.String(), "expiration_time": 1000})
	executePulseArtifact(t, chain, ctx, owner, oracleAddress,
		json.RawMessage(fmt.Sprintf(`{"create_permission_group":{"addresses":[%q]}}`, owner.String())))
	executePulseArtifact(t, chain, ctx, owner, oracleAddress,
		json.RawMessage(`{"create_token":{"base":"usdc","permission_group":1}}`))
	executePulseArtifact(t, chain, ctx, owner, oracleAddress,
		json.RawMessage(`{"set_prices":{"prices":[[1,"1"]]}}`))
	contract := instantiatePulseArtifact(t, chain, ctx, owner, store(previous, false),
		map[string]any{"owner": owner.String(), "oracle_address": oracleAddress.String(), "markets": map[string]any{}})
	executePulseArtifact(t, chain, ctx, owner, contract, json.RawMessage(
		`{"admin":{"update_collaterals":{"collaterals":{"TokenIndex(1)":{"name":"usdc","is_active":true,"denom":"uusd"}}}}}`))

	targetCodeID := store(target, true)
	// Keep the Wasm but remove the serialized module to model a cold migration.
	// No call has loaded the target into the VM's in-memory cache.
	modules, err := filepath.Glob(filepath.Join("data", "wasm", "cache", "modules", "*", "*",
		fmt.Sprintf("%x.module", sha256.Sum256(target))))
	require.NoError(t, err)
	require.Len(t, modules, 1)
	require.NoError(t, os.Remove(modules[0]))

	migrate := &wasmtypes.MsgMigrateContract{
		Sender: owner.String(), Contract: contract.String(), CodeID: targetCodeID, Msg: []byte("{}"),
	}
	handler := chain.MsgServiceRouter().Handler(migrate)
	startGas := ctx.GasMeter().GasConsumed()
	loadBefore := wasmbench.Load1(t)
	start := time.Now()
	result, err := handler(ctx, migrate)
	elapsed := time.Since(start)
	loadAfter := wasmbench.Load1(t)
	gas := ctx.GasMeter().GasConsumed() - startGas
	require.NoError(t, err)
	require.Equal(t, targetCodeID, chain.WasmKeeper.GetContractInfo(ctx, contract).CodeID)
	require.FileExists(t, modules[0])
	logKeeperCompileCost(t, "keeper_cold_migrate", target, result, elapsed, gas, loadBefore, loadAfter)
}

func logKeeperCompileCost(t *testing.T, name string, wasm []byte, result *sdk.Result, elapsed time.Duration, gas uint64, loadBefore, loadAfter float64) {
	t.Helper()
	events, err := json.Marshal(result.Events)
	require.NoError(t, err)
	row, err := json.Marshal(map[string]any{
		"case": name, "wall_ns": elapsed.Nanoseconds(), "sdk_gas": gas,
		"load_1m_before": loadBefore, "load_1m_after": loadAfter,
		"wasm_bytes": len(wasm), "wasm_sha256": fmt.Sprintf("%x", sha256.Sum256(wasm)),
		"events_sha256":   fmt.Sprintf("%x", sha256.Sum256(events)),
		"response_sha256": fmt.Sprintf("%x", sha256.Sum256(result.Data)),
	})
	require.NoError(t, err)
	fmt.Printf("KEEPER_COMPILE_COST %s\n", row)
}
