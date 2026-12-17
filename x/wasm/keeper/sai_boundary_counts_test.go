//go:build wasmbench

package keeper_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	clienttx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx/signing"
	authsigning "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/signing"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

type countReplay struct {
	Events  string                  `json:"events"`
	Perp    string                  `json:"perp"`
	Vault   string                  `json:"vault"`
	Bank    string                  `json:"bank"`
	Oracle  string                  `json:"oracle"`
	SDKGas  uint64                  `json:"sdk_gas"`
	Metrics map[string]uint64       `json:"metrics,omitempty"`
	Calls   []*wasmbench.CallCounts `json:"calls,omitempty"`
}

func TestSaiBoundaryCounts(t *testing.T) {
	artifacts := loadSweepArtifacts(t, saiSweepArtifactDir(t))
	previous := app.WasmEngineDecorator
	t.Cleanup(func() { app.WasmEngineDecorator = previous })
	newChain := func(t *testing.T, counts *wasmbench.Counts) *app.NibiruApp {
		t.Helper()
		app.WasmEngineDecorator = func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
			t.Cleanup(engine.Cleanup)
			if counts == nil {
				return engine
			}
			return wasmbench.WrapEngine(engine, counts)
		}
		db, err := dbm.NewDB("boundary-counts", dbm.PebbleDBBackend, t.TempDir())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		chain, _ := testapp.NewNibiruTestAppWithDB(db, nil)
		return chain
	}

	results := make(map[string]map[string]countReplay)
	for _, workload := range saiSweepWorkloads {
		t.Run(workload.name, func(t *testing.T) {
			results[workload.name] = checkCountReplays(t, func(t *testing.T, enabled bool) map[string]countReplay {
				var counts wasmbench.Counts
				app.WasmEngineDecorator = previous
				if enabled {
					app.WasmEngineDecorator = func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
						return wasmbench.WrapEngine(engine, &counts)
					}
				}
				sample := newSaiSweepSample(t, artifacts, workload, sweepPebble)
				defer sample.close()
				chain, fixture := sample.chain, sample.fixture
				counts.ContractLabels = map[string]string{
					fixture.oracle.String(): "oracle",
					fixture.perp.String():   "perp",
					fixture.pulse.String():  "sai_pulse",
					fixture.vault.String():  "vault",
					fixture.minter.String(): "vault_token_minter",
				}
				if addr, ok := chain.ConsensusKeeper.ContractAddr(fixture.ctx); ok {
					counts.ContractLabels[addr.String()] = "x/consensus"
				}
				counts.Enabled = enabled
				gasBefore := fixture.ctx.GasMeter().GasConsumed()
				events := chain.EndBlocker(fixture.ctx, sdk.RequestEndBlock{Height: fixture.ctx.BlockHeight()}).Events
				gas := fixture.ctx.GasMeter().GasConsumed() - gasBefore
				counts.Enabled = false
				require.Equal(t, fixture.want, outcomeStatuses(events))
				chain.Commit()
				sample.fixture.ctx = chain.NewUncachedContext(false, fixture.ctx.BlockHeader())
				return map[string]countReplay{sweepPebble: countOutcome(t, sample, events, gas, &counts)}
			})
		})
	}

	t.Run("w4", func(t *testing.T) {
		results["w4"] = checkCountReplays(t, func(t *testing.T, enabled bool) map[string]countReplay {
			var counts wasmbench.Counts
			var decorator *wasmbench.Counts
			if enabled {
				decorator = &counts
			}
			chain := newChain(t, decorator)
			return countUserTransactions(t, chain, artifacts, &counts)
		})
	})
	path := os.Getenv("WBB_E1_OUTPUT")
	if t.Failed() || path == "" {
		return
	}
	writeCountRecords(t, path, baselineMetadata(t, artifacts), results)
}

func checkCountReplays(t *testing.T, replay func(*testing.T, bool) map[string]countReplay) map[string]countReplay {
	t.Helper()
	var plain, first, second map[string]countReplay
	t.Run("plain", func(t *testing.T) { plain = replay(t, false) })
	t.Run("counted", func(t *testing.T) { first = replay(t, true) })
	t.Run("repeat", func(t *testing.T) { second = replay(t, true) })
	if t.Failed() {
		return nil
	}

	require.Equal(t, first, second, "two counting replays differ")
	require.Equal(t, slices.Sorted(maps.Keys(plain)), slices.Sorted(maps.Keys(first)))
	for _, name := range slices.Sorted(maps.Keys(first)) {
		measured := first[name]
		require.Positive(t, measured.Metrics["vm_calls"], name)
		require.Equal(t, 2*measured.Metrics["query_calls"], measured.Metrics["querier_gas_meter_reads"], name)
		uninstrumented := measured
		uninstrumented.Metrics, uninstrumented.Calls = nil, nil
		want := plain[name]
		want.Metrics, want.Calls = nil, nil
		require.Equal(t, want, uninstrumented, name)

		t.Logf("E1_HASHES %s events=%s perp=%s vault=%s trader=%s oracle=%s sdk_gas=%d", name, measured.Events, measured.Perp, measured.Vault, measured.Bank, measured.Oracle, measured.SDKGas)
		raw, err := json.Marshal(measured)
		require.NoError(t, err)
		t.Logf("E1_COUNTS %s %s", name, raw)
	}
	return first
}

func countOutcome(t *testing.T, sample saiSweepSample, events []abci.Event, gas uint64, counts *wasmbench.Counts) countReplay {
	t.Helper()
	hashes := hashSaiSweep(t, sample, events)
	require.NotEmpty(t, sample.fixture.oracle)
	oracle := sha256.New()
	encoder := json.NewEncoder(oracle)
	sample.chain.WasmKeeper.IterateContractState(sample.fixture.ctx, sample.fixture.oracle, func(key, value []byte) bool {
		require.NoError(t, encoder.Encode([2][]byte{key, value}))
		return false
	})
	return countReplay{
		Events:  fmt.Sprintf("%x", hashes.Events),
		Perp:    fmt.Sprintf("%x", hashes.Perp),
		Vault:   fmt.Sprintf("%x", hashes.Vault),
		Bank:    fmt.Sprintf("%x", hashes.Trader),
		Oracle:  fmt.Sprintf("%x", oracle.Sum(nil)),
		SDKGas:  gas,
		Metrics: counts.Totals(),
		Calls:   counts.Calls,
	}
}

func writeCountRecords(t *testing.T, path string, record wasmbench.Record, results map[string]map[string]countReplay) {
	t.Helper()
	record.Experiment, record.Lane = "e1", "l1"
	record.Commits["l0"] = os.Getenv("WBB_L0_COMMIT")
	require.NotEmpty(t, record.Commits["l0"], "set WBB_L0_COMMIT to the merged l0 revision")
	load, err := os.ReadFile("/proc/loadavg")
	require.NoError(t, err)
	record.Load1, err = strconv.ParseFloat(strings.Fields(string(load))[0], 64)
	require.NoError(t, err)
	record.At = time.Now().UTC()
	record.Schema, record.Unit, record.N = "wbb/v1", "count", 1
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	require.NoError(t, err)
	defer func() { require.NoError(t, output.Close()) }()
	encoder := json.NewEncoder(output)
	writeMetrics := func(metrics map[string]uint64, call *wasmbench.CountedCall) {
		t.Helper()
		for _, metric := range slices.Sorted(maps.Keys(metrics)) {
			record.Metric = metric
			value := float64(metrics[metric])
			record.Min, record.Median, record.Max = value, value, value
			record.Samples = []float64{value}
			require.NoError(t, encoder.Encode(struct {
				wasmbench.Record
				Call *wasmbench.CountedCall `json:"call,omitempty"`
			}{Record: record, Call: call}))
		}
	}
	for _, workload := range slices.Sorted(maps.Keys(results)) {
		record.Workload = workload
		for _, variant := range slices.Sorted(maps.Keys(results[workload])) {
			record.Variant = variant
			replay := results[workload][variant]
			writeMetrics(replay.Metrics, nil)
			for _, call := range replay.Calls {
				writeMetrics(call.Totals(), &call.CountedCall)
			}
		}
	}
}

func countUserTransactions(t *testing.T, chain *app.NibiruApp, artifacts map[string]sweepArtifact, counts *wasmbench.Counts) map[string]countReplay {
	t.Helper()
	baseapp.SetChainID(eth.EIP155ChainID_Testnet)(chain.BaseApp)
	header := testapp.NewContext(chain).BlockHeader()
	header.ChainID = eth.EIP155ChainID_Testnet
	header.Time = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	chain.BeginBlock(sdk.RequestBeginBlock{Header: header})
	ctx := chain.GetContextForDeliverTx(nil)
	owner := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	oracle, perp, pulse, vault, minter := deploySweepContracts(t, chain, ctx, owner, artifacts, 1, false)

	counts.ContractLabels = map[string]string{
		oracle.String(): "oracle", perp.String(): "perp", pulse.String(): "sai_pulse", vault.String(): "vault", minter.String(): "vault_token_minter",
	}

	key := secp256k1.GenPrivKeyFromSecret([]byte("E1 fixture signer"))
	trader := sdk.AccAddress(key.PubKey().Address())
	collateral := sdk.NewInt64Coin("uusd", 100_000_000)
	require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, trader, sdk.NewCoins(
		collateral, sdk.NewInt64Coin("unibi", 10_000_000),
	)))
	// Oracle posts use the same local account, granted permission during setup.
	executePulseArtifact(t, chain, ctx, owner, oracle, json.RawMessage(fmt.Sprintf(
		`{"update_permission_group":{"group_id":1,"new_addresses":[%q,%q]}}`, owner.String(), trader.String(),
	)))
	// W4 measures a market fill in DeliverTx. Explicitly choose immediate
	// settlement so the open does not schedule a later EndBlock fill.
	executePulseArtifact(t, chain, ctx, owner, perp, json.RawMessage(
		`{"admin":{"update_market_order_config":{"fill_at_next_oracle_price":false,"require_price_source_time":false}}}`,
	))
	chain.Commit()

	outcomes := make(map[string]countReplay)
	runTx := func(variant string, contract sdk.AccAddress, msg string, funds sdk.Coins) sdk.Context {
		t.Helper()
		header.Height++
		header.Time = header.Time.Add(time.Second)
		chain.BeginBlock(sdk.RequestBeginBlock{Header: header})
		ctx = chain.GetContextForDeliverTx(nil)
		tx := signCountTx(t, chain, ctx, key, &wasmtypes.MsgExecuteContract{
			Sender: trader.String(), Contract: contract.String(), Msg: []byte(msg), Funds: funds,
		})
		counts.Calls = nil
		counts.Enabled = true
		result := chain.DeliverTx(sdk.RequestDeliverTx{Tx: tx})
		counts.Enabled = false
		require.Zero(t, result.Code, "%s: %s", variant, result.Log)
		chain.Commit()
		sample := saiSweepSample{
			chain:   chain,
			fixture: saiSweepFixture{ctx: chain.NewUncachedContext(false, header), perp: perp, vault: vault, trader: trader, oracle: oracle},
		}
		outcomes[variant] = countOutcome(t, sample, result.Events, uint64(result.GasUsed), counts)
		return sample.fixture.ctx
	}
	checkTrade := func(ctx sdk.Context, wantOpen bool) {
		t.Helper()
		payload := fmt.Sprintf(`{"get_trade_raw":{"trader":%q,"index":0}}`, trader.String())
		raw, err := chain.WasmKeeper.QuerySmart(ctx, perp, []byte(payload))
		require.NoError(t, err)
		var trade struct {
			Kind string `json:"trade_type"`
			Open bool   `json:"is_open"`
		}
		require.NoError(t, json.Unmarshal(raw, &trade))
		require.Equal(t, "trade", trade.Kind)
		require.Equal(t, wantOpen, trade.Open)
	}

	open := runTx("open", perp, `{"open_trade":{"market_index":"MarketIndex(0)","leverage":"5","long":true,"trade_type":"trade","open_price":"101","slippage_p":"0.005","is_evm_origin":false,"collateral_amount":"100000000"}}`, sdk.NewCoins(collateral))
	checkTrade(open, true)
	closed := runTx("close", perp, `{"close_trade":{"trade_index":"UserTradeIndex(0)"}}`, nil)
	checkTrade(closed, false)
	runTx("oracle", oracle, fmt.Sprintf(`{"set_prices_with_source_time":{"prices":[[2,"102",%d]]}}`, header.Time.Add(time.Second).UnixMilli()), nil)
	return outcomes
}

func signCountTx(t *testing.T, chain *app.NibiruApp, ctx sdk.Context, key *secp256k1.PrivKey, msg sdk.Msg) []byte {
	t.Helper()
	cfg := chain.GetTxConfig()
	builder := cfg.NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msg))
	builder.SetGasLimit(5_000_000)
	builder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin("unibi", 200_000)))
	signer := sdk.AccAddress(key.PubKey().Address())
	account := chain.AccountKeeper.GetAccount(ctx, signer)
	require.NotNil(t, account)
	mode := cfg.SignModeHandler().DefaultMode()
	seq := account.GetSequence()
	require.NoError(t, builder.SetSignatures(signing.SignatureV2{
		PubKey: key.PubKey(), Data: &signing.SingleSignatureData{SignMode: mode}, Sequence: seq,
	}))
	sig, err := clienttx.SignWithPrivKey(mode, authsigning.SignerData{
		Address: signer.String(), ChainID: ctx.ChainID(), AccountNumber: account.GetAccountNumber(),
		Sequence: seq, PubKey: key.PubKey(),
	}, builder, key, cfg, seq)
	require.NoError(t, err)
	require.NoError(t, builder.SetSignatures(sig))
	tx, err := cfg.TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	return tx
}
