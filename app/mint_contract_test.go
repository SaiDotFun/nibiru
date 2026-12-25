package app_test

import (
	"crypto/sha256"
	"slices"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	mintkeeper "github.com/NibiruChain/nibiru/v2/x/mint/keeper"
	"github.com/NibiruChain/nibiru/v2/x/mint/mintmod"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func seedMintBoundary(t *testing.T, chain *app.NibiruApp, ctx sdk.Context) {
	t.Helper()
	params := mint.DefaultParams()
	params.InflationEnabled = true
	params.HasInflationStarted = true
	chain.InflationKeeper.Params.Set(ctx, params)
	chain.InflationKeeper.NumSkippedEpochs.Set(ctx, 2)
	chain.EpochsKeeper.Epochs.Insert(ctx, epochs.DayEpochID, epochs.EpochInfo{
		Identifier:              epochs.DayEpochID,
		StartTime:               ctx.BlockTime().Add(-32 * 24 * time.Hour),
		Duration:                24 * time.Hour,
		CurrentEpoch:            32,
		CurrentEpochStartTime:   ctx.BlockTime().Add(-24 * time.Hour),
		CurrentEpochStartHeight: ctx.BlockHeight() - 1,
		EpochCountingStarted:    true,
	})
	// An existing residue must go to the strategic reserve alongside this day's share.
	require.NoError(t, chain.BankKeeper.MintCoins(ctx, mint.ModuleName, sdk.NewCoins(
		sdk.NewInt64Coin(appconst.DENOM_UNIBI, 7),
	)))
}

func mintBalances(t *testing.T, chain *app.NibiruApp, ctx sdk.Context) []string {
	t.Helper()
	root, err := chain.SudoKeeper.GetRootAddr(ctx)
	require.NoError(t, err)
	denom := appconst.DENOM_UNIBI
	return []string{
		chain.BankKeeper.GetSupply(ctx, denom).Amount.String(),
		chain.BankKeeper.GetBalance(ctx, chain.AccountKeeper.GetModuleAddress(authtypes.FeeCollectorName), denom).Amount.String(),
		chain.BankKeeper.GetBalance(ctx, chain.AccountKeeper.GetModuleAddress(mint.ModuleName), denom).Amount.String(),
		chain.BankKeeper.GetBalance(ctx, root, denom).Amount.String(),
		chain.DistrKeeper.GetFeePool(ctx).CommunityPool.String(),
	}
}

func mintQueries(t *testing.T, chain *app.NibiruApp, ctx sdk.Context) []any {
	t.Helper()
	query := mintkeeper.NewQuerier(chain.InflationKeeper)
	grpcCtx := sdk.WrapSDKContext(ctx)
	params, err := query.Params(grpcCtx, &mint.QueryParamsRequest{})
	require.NoError(t, err)
	period, err := query.Period(grpcCtx, &mint.QueryPeriodRequest{})
	require.NoError(t, err)
	skipped, err := query.SkippedEpochs(grpcCtx, &mint.QuerySkippedEpochsRequest{})
	require.NoError(t, err)
	provision, err := query.EpochMintProvision(grpcCtx, &mint.QueryEpochMintProvisionRequest{})
	require.NoError(t, err)
	rate, err := query.InflationRate(grpcCtx, &mint.QueryInflationRateRequest{})
	require.NoError(t, err)
	supply, err := query.CirculatingSupply(grpcCtx, &mint.QueryCirculatingSupplyRequest{})
	require.NoError(t, err)
	return []any{params, period, skipped, provision, rate, supply}
}

func registerMintUpgrade(chain *app.NibiruApp) {
	u := upgrades.UpgradeMintWasm
	chain.UpgradeKeeper.SetUpgradeHandler(u.UpgradeName, u.Handler.Handler(chain.ModuleManager, chain.Configurator(), &chain.PublicKeepers))
}

func TestMintContractCutoverAtDailyBoundary(t *testing.T) {
	legacy, legacyCtx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	cutover, cutoverCtx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	blockTime := time.Unix(1_800_000_000, 0).UTC()
	legacyCtx = legacyCtx.WithBlockHeight(77).WithBlockTime(blockTime)
	cutoverCtx = cutoverCtx.WithBlockHeight(77).WithBlockTime(blockTime)
	seedMintBoundary(t, legacy, legacyCtx)
	seedMintBoundary(t, cutover, cutoverCtx)
	hash := sha256.Sum256(mint.ContractWasm())
	predicted := wasmkeeper.BuildContractAddressPredictable(hash[:], mintkeeper.ContractSender(), []byte("x-mint"), nil)
	require.Nil(t, cutover.AccountKeeper.GetAccount(cutoverCtx, predicted))

	registerMintUpgrade(cutover)
	plan := upgradetypes.Plan{Name: upgrades.UpgradeMintWasm.UpgradeName, Height: cutoverCtx.BlockHeight()}
	require.NoError(t, cutover.UpgradeKeeper.ScheduleUpgrade(cutoverCtx, plan))
	_, active := cutover.InflationKeeper.ContractAddr(cutoverCtx)
	require.False(t, active)
	initial := cutover.BankKeeper.GetSupply(cutoverCtx, appconst.DENOM_UNIBI).Amount

	legacyEvents := legacy.BeginBlocker(legacyCtx, sdk.RequestBeginBlock{Header: legacyCtx.BlockHeader()})
	cutoverEvents := cutover.BeginBlocker(cutoverCtx, sdk.RequestBeginBlock{Header: cutoverCtx.BlockHeader()})

	addr, active := cutover.InflationKeeper.ContractAddr(cutoverCtx)
	require.Equal(t, predicted, addr)
	require.True(t, active)
	require.True(t, cutover.WasmKeeper.IsPinnedCode(cutoverCtx, cutover.WasmKeeper.GetContractInfo(cutoverCtx, addr).CodeID))
	// The direct smart query reads bank state. Fixed gRPC queries pass a snapshot.
	supply, err := cutover.WasmKeeper.QuerySmart(cutoverCtx, addr, []byte(`{"circulating_supply":{}}`))
	require.NoError(t, err)
	require.JSONEq(t, `"`+cutover.BankKeeper.GetSupply(cutoverCtx, appconst.DENOM_UNIBI).Amount.String()+`.000000000000000000"`, string(supply))
	snapshot, err := cutover.InflationKeeper.ContractState(cutoverCtx)
	require.NoError(t, err)
	require.EqualValues(t, 1, snapshot.Period)
	require.EqualValues(t, 2, snapshot.SkippedEpochs)
	firstDay := mint.CalculateEpochMintProvision(snapshot.Params, 0).TruncateInt()
	require.Equal(t, initial.Add(firstDay), cutover.BankKeeper.GetSupply(cutoverCtx, appconst.DENOM_UNIBI).Amount)
	require.Equal(t, mintBalances(t, legacy, legacyCtx), mintBalances(t, cutover, cutoverCtx))
	require.Equal(t, mintQueries(t, legacy, legacyCtx), mintQueries(t, cutover, cutoverCtx))
	require.NotEmpty(t, legacyEvents.Events)
	events := cutoverEvents.Events[:0]
	for _, event := range cutoverEvents.Events {
		switch event.Type {
		case wasmtypes.EventTypeStoreCode, wasmtypes.EventTypeInstantiate, wasmtypes.EventTypePinCode:
			continue
		}
		events = append(events, event)
	}
	require.Equal(t, legacyEvents.Events, events)
	_, err = cutover.InflationKeeper.Params.Get(cutoverCtx)
	require.Error(t, err)
	require.Zero(t, cutover.InflationKeeper.CurrentPeriod.Peek(cutoverCtx))
	require.NoError(t, cutover.InflationKeeper.ActivateContract(cutoverCtx))
	gotAddr, active := cutover.InflationKeeper.ContractAddr(cutoverCtx)
	require.True(t, active)
	require.Equal(t, addr, gotAddr)

	for _, target := range []struct {
		app *app.NibiruApp
		ctx sdk.Context
	}{
		{legacy, legacyCtx},
		{cutover, cutoverCtx},
	} {
		ctx := target.ctx.WithBlockTime(blockTime.Add(24 * time.Hour)).WithBlockHeight(78)
		target.app.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
	}
	secondDay := mint.CalculateEpochMintProvision(snapshot.Params, 1).TruncateInt()
	require.Equal(t, initial.Add(firstDay).Add(secondDay), cutover.BankKeeper.GetSupply(cutoverCtx, appconst.DENOM_UNIBI).Amount)
	require.Equal(t, mintBalances(t, legacy, legacyCtx), mintBalances(t, cutover, cutoverCtx))
}

func TestMintStaysNativeOnUnregisteredGenesis(t *testing.T) {
	for _, upgrade := range upgrades.AllUpgrades {
		require.NotEqual(t, "x-mint-wasm", upgrade.UpgradeName)
	}
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	require.False(t, chain.UpgradeKeeper.HasHandler(upgrades.UpgradeMintWasm.UpgradeName))
	metered := ctx.WithGasMeter(sdk.NewGasMeter(10_000))
	_, active := chain.InflationKeeper.ContractAddr(metered)
	require.False(t, active)
	require.Zero(t, metered.GasMeter().GasConsumed())
	seedMintBoundary(t, chain, ctx)
	want := mintmod.ExportGenesis(ctx, chain.InflationKeeper)

	imported, importedCtx := restoreUpgradeTestGenesis(t, chain, ctx)
	_, active = imported.InflationKeeper.ContractAddr(importedCtx)
	require.False(t, active)
	require.Equal(t, want, mintmod.ExportGenesis(importedCtx, imported.InflationKeeper))
}

func TestMintRejectsUnregisteredInstanceOnImport(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	addr, active := chain.InflationKeeper.ContractAddr(ctx)
	require.True(t, active)
	store := ctx.KVStore(chain.GetKey(wasmtypes.StoreKey))
	store.Delete(append(wasmtypes.XContractPrefix, "x/mint"...))
	store.Delete(append(wasmtypes.XRolePrefix, addr...))
	// Module genesis writes the native snapshot before checking the registry.
	chain.InflationKeeper.Params.Set(ctx, mint.DefaultParams())
	require.ErrorContains(t, chain.InflationKeeper.InitContract(ctx, false), "unregistered x-mint contract")
	_, active = chain.InflationKeeper.ContractAddr(ctx)
	require.False(t, active)
}

func TestMintContractAuthorityAndGenesisRestore(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	addr, active := chain.InflationKeeper.ContractAddr(ctx)
	require.True(t, active)
	root, err := chain.SudoKeeper.GetRootAddr(ctx)
	require.NoError(t, err)
	atDepthLimit := wasmtypes.WithQueryStackSize(ctx, wasmtypes.DefaultMaxQueryStackSize).
		WithGasMeter(sdk.NewGasMeter(2_000_000))
	_, err = chain.WasmKeeper.QuerySmart(atDepthLimit, addr, []byte(`{"state":{}}`))
	require.ErrorIs(t, err, wasmtypes.ErrExceedMaxQueryStackSize)
	require.Equal(t, mintQueries(t, chain, ctx), mintQueries(t, chain, atDepthLimit))
	require.Positive(t, atDepthLimit.GasMeter().GasConsumed())
	msg := []byte(`{"toggle_inflation":{"enabled":true}}`)
	server := wasmkeeper.NewMsgServerImpl(&chain.WasmKeeper)
	execute := func(sender sdk.AccAddress, payload []byte) error {
		_, err := server.ExecuteContract(sdk.WrapSDKContext(ctx), &wasmtypes.MsgExecuteContract{Sender: sender.String(), Contract: addr.String(), Msg: payload})
		return err
	}
	member := authtypes.NewModuleAddress("other")
	require.Error(t, execute(member, msg))
	sudoers, err := chain.SudoKeeper.Sudoers.Get(ctx)
	require.NoError(t, err)
	sudoers.Roles = []sudo.RoleMembers{{Role: sudo.RoleChainParams, Members: []string{member.String()}}}
	chain.SudoKeeper.Sudoers.Set(ctx, sudoers)
	require.NoError(t, execute(member, msg))
	require.Error(t, execute(member, []byte(`{"edit_params":{"epochs_per_period":"0"}}`)))
	require.Error(t, execute(root, []byte(`{"after_epoch_end":{"epoch_identifier":"day","epoch_number":"30"}}`)))
	require.NoError(t, execute(root, msg))
	require.True(t, chain.InflationKeeper.GetParams(ctx).InflationEnabled)
	require.NoError(t, execute(root, []byte(`{"edit_params":{"max_period":"17"}}`)))
	require.EqualValues(t, 17, chain.InflationKeeper.GetParams(ctx).MaxPeriod)
	_, err = chain.WasmKeeper.Sudo(ctx, addr, msg)
	require.Error(t, err)
	gov := wasmkeeper.NewGovPermissionKeeper(&chain.WasmKeeper)
	_, err = gov.Migrate(ctx, addr, root, chain.WasmKeeper.GetContractInfo(ctx, addr).CodeID, []byte(`{}`))
	require.ErrorContains(t, err, "software upgrade")
	err = gov.UpdateContractAdmin(ctx, addr, root, root)
	require.ErrorContains(t, err, "software upgrade")

	keeper := chain.InflationKeeper.Sudo()
	require.NoError(t, keeper.ToggleInflation(ctx, true, root))
	factors := []sdkmath.LegacyDec{
		sdkmath.LegacyZeroDec(), sdkmath.LegacyZeroDec(), sdkmath.LegacyZeroDec(),
		sdkmath.LegacyZeroDec(), sdkmath.LegacyZeroDec(), sdkmath.LegacyMustNewDecFromStr("0.0000001"),
	}
	require.NoError(t, keeper.EditInflationParams(ctx, mint.MsgEditInflationParams{
		PolynomialFactors: factors,
	}, root))
	chain.EpochsKeeper.AfterEpochEnd(ctx, epochs.DayEpochID, 30)
	require.Equal(t, "0", chain.BankKeeper.GetBalance(ctx, chain.AccountKeeper.GetModuleAddress(mint.ModuleName), appconst.DENOM_UNIBI).Amount.String())
	require.NoError(t, keeper.ToggleInflation(ctx, false, root))
	chain.EpochsKeeper.AfterEpochEnd(ctx, epochs.DayEpochID, 31)
	require.NoError(t, keeper.ToggleInflation(ctx, true, root))
	max := sdkmath.NewInt(1)
	require.NoError(t, keeper.EditInflationParams(ctx, mint.MsgEditInflationParams{MaxPeriod: &max}, root))
	state, err := chain.InflationKeeper.ContractState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, state.Period)
	require.EqualValues(t, 1, state.SkippedEpochs)
	require.Equal(t, &state, mintmod.ExportGenesis(ctx.WithBlockTime(time.Time{}), chain.InflationKeeper))
	supply := chain.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount
	chain.EpochsKeeper.AfterEpochEnd(ctx, epochs.DayEpochID, 61)
	require.Equal(t, supply, chain.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount)

	imported, importedCtx := restoreUpgradeTestGenesis(t, chain, ctx)
	importedAddr, active := imported.InflationKeeper.ContractAddr(importedCtx)
	require.True(t, active)
	require.True(t, imported.WasmKeeper.IsPinnedCode(importedCtx, imported.WasmKeeper.GetContractInfo(importedCtx, importedAddr).CodeID))
	require.Equal(t, addr, importedAddr)
	require.Equal(t, mintQueries(t, chain, ctx), mintQueries(t, imported, importedCtx))
}

func TestMintContractSurvivesRestart(t *testing.T) {
	db := tmdb.NewMemDB()
	chain, _ := testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
	ctx := testapp.NewContext(chain)
	seedMintBoundary(t, chain, ctx)
	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	addr, active := chain.InflationKeeper.ContractAddr(ctx)
	require.True(t, active)
	want := mintQueries(t, chain, ctx)
	chain.EndBlock(sdk.RequestEndBlock{Height: ctx.BlockHeight()})
	chain.Commit()

	restarted := app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{})
	restartedCtx, err := restarted.CreateQueryContext(0, false)
	require.NoError(t, err)
	got, active := restarted.InflationKeeper.ContractAddr(restartedCtx)
	require.True(t, active)
	require.True(t, restarted.WasmKeeper.IsPinnedCode(restartedCtx, restarted.WasmKeeper.GetContractInfo(restartedCtx, got).CodeID))
	require.Equal(t, addr, got)
	require.Equal(t, want, mintQueries(t, restarted, restartedCtx))

	before := restarted.BankKeeper.GetSupply(restartedCtx, appconst.DENOM_UNIBI).Amount
	header := cmtproto.Header{Height: restarted.LastBlockHeight() + 1, Time: ctx.BlockTime().Add(time.Second)}
	restarted.BeginBlock(sdk.RequestBeginBlock{Header: header})
	next := restarted.NewContext(false, header)
	state, err := restarted.InflationKeeper.ContractState(next)
	require.NoError(t, err)
	require.EqualValues(t, 1, state.Period)
	payout := mint.CalculateEpochMintProvision(state.Params, 0).TruncateInt()
	require.Equal(t, before.Add(payout), restarted.BankKeeper.GetSupply(next, appconst.DENOM_UNIBI).Amount)
}

func TestMintHistoricalQueries(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	seedMintBoundary(t, chain, ctx)
	want := mintQueries(t, chain, ctx)
	chain.EndBlock(sdk.RequestEndBlock{Height: ctx.BlockHeight()})
	chain.Commit()
	height := chain.LastBlockHeight()
	header := cmtproto.Header{Height: height + 1, Time: ctx.BlockTime().Add(time.Hour)}
	chain.BeginBlock(sdk.RequestBeginBlock{Header: header})
	next := chain.NewContext(false, header)
	require.NoError(t, chain.InflationKeeper.ActivateContract(next))
	chain.EpochsKeeper.AfterEpochEnd(next, epochs.DayEpochID, 62)
	require.NotEqual(t, want, mintQueries(t, chain, next))
	chain.EndBlock(sdk.RequestEndBlock{Height: header.Height})
	chain.Commit()
	historical, err := chain.CreateQueryContext(height, false)
	require.NoError(t, err)
	_, active := chain.InflationKeeper.ContractAddr(historical)
	require.False(t, active)
	require.Equal(t, want, mintQueries(t, chain, historical))
}

func TestMintUpgradeAccount(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	ctx = ctx.WithBlockHeight(77)
	hash := sha256.Sum256(mint.ContractWasm())
	addr := wasmkeeper.BuildContractAddressPredictable(hash[:], mintkeeper.ContractSender(), []byte("x-mint"), nil)
	coins := sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_234_567))
	require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, addr, coins))
	before := chain.AccountKeeper.GetAccount(ctx, addr)
	require.NotNil(t, before)
	registerMintUpgrade(chain)
	plan := upgradetypes.Plan{Name: upgrades.UpgradeMintWasm.UpgradeName, Height: ctx.BlockHeight()}
	require.NoError(t, chain.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
	chain.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
	got, active := chain.InflationKeeper.ContractAddr(ctx)
	require.True(t, active)
	require.Equal(t, addr, got)
	require.Equal(t, before, chain.AccountKeeper.GetAccount(ctx, addr))
	require.Equal(t, coins, chain.BankKeeper.GetAllBalances(ctx, addr))
}

func TestMintActivationChecksInflationAccount(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	addr, active := chain.InflationKeeper.ContractAddr(ctx)
	require.True(t, active)
	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	store := ctx.KVStore(chain.UnsafeFindStoreKey(wasmtypes.StoreKey))
	key := append(wasmtypes.GetContractStorePrefix(addr), []byte("inflation_account")...)
	store.Set(key, []byte(`"`+mintkeeper.ContractSender().String()+`"`))
	require.ErrorContains(t, chain.InflationKeeper.ActivateContract(ctx), "invalid x-mint inflation account")
}

func TestMintHarvestByElapsedTime(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	start := ctx.BlockTime()
	seedMintBoundary(t, chain, ctx.WithBlockTime(start.Add(24*time.Hour)))
	params := chain.InflationKeeper.GetParams(ctx)
	// 3,090 unibi per period. Each day pays 30, 30 and 43 unibi.
	params.PolynomialFactors = []sdkmath.LegacyDec{sdkmath.LegacyMustNewDecFromStr("0.003090")}
	params.InflationDistribution = mint.InflationDistribution{
		StakingRewards:    sdkmath.LegacyMustNewDecFromStr("0.3"),
		CommunityPool:     sdkmath.LegacyMustNewDecFromStr("0.3"),
		StrategicReserves: sdkmath.LegacyMustNewDecFromStr("0.4"),
	}
	chain.InflationKeeper.Params.Set(ctx, params)
	initial := chain.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount
	root, err := chain.SudoKeeper.GetRootAddr(ctx)
	require.NoError(t, err)
	reserve := chain.BankKeeper.GetBalance(ctx, root, appconst.DENOM_UNIBI).Amount
	const interval = mintmod.HarvestInterval
	check := func(height int64, elapsed time.Duration, issued int64) {
		t.Helper()
		ctx = ctx.WithBlockHeight(height).WithBlockTime(start.Add(elapsed))
		chain.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
		require.Equal(t, initial.AddRaw(issued), chain.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount)
	}
	check(interval, time.Hour, 0) // Unregistered chains stay daily.
	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	check(2*interval-1, 5*time.Hour, 0)
	check(2*interval, 6*time.Hour, 24)
	state, err := chain.InflationKeeper.ContractState(ctx)
	require.NoError(t, err)
	require.Zero(t, state.Period)
	require.EqualValues(t, 2, state.SkippedEpochs)
	chain, ctx = restoreUpgradeTestGenesis(t, chain, ctx)
	check(3*interval, 18*time.Hour, 76)
	check(4*interval, 24*time.Hour, 103)
	// Only the first payment sweeps the pre-existing 7 unibi.
	require.Equal(t, reserve.AddRaw(50), chain.BankKeeper.GetBalance(ctx, root, appconst.DENOM_UNIBI).Amount)
	require.True(t, chain.BankKeeper.GetBalance(ctx, chain.AccountKeeper.GetModuleAddress(mint.ModuleName), appconst.DENOM_UNIBI).IsZero())
	state, err = chain.InflationKeeper.ContractState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, state.Period)
	require.EqualValues(t, 2, state.SkippedEpochs)
	check(5*interval, 30*time.Hour, 127)
}

// TestMintSwitchKeepsDailyTotals pays one day natively, switches to the
// contract mid-day, restarts from exported genesis, and checks that every
// day still issues its full daily amount.
func TestMintSwitchKeepsDailyTotals(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	start := ctx.BlockTime()
	// Day 32 runs from start to start + 24h.
	seedMintBoundary(t, chain, ctx.WithBlockTime(start.Add(24*time.Hour)))
	params := chain.InflationKeeper.GetParams(ctx)
	// 3,090 unibi per period. Each day pays 30, 30 and 43 unibi.
	params.PolynomialFactors = []sdkmath.LegacyDec{sdkmath.LegacyMustNewDecFromStr("0.003090")}
	params.InflationDistribution = mint.InflationDistribution{
		StakingRewards:    sdkmath.LegacyMustNewDecFromStr("0.3"),
		CommunityPool:     sdkmath.LegacyMustNewDecFromStr("0.3"),
		StrategicReserves: sdkmath.LegacyMustNewDecFromStr("0.4"),
	}
	chain.InflationKeeper.Params.Set(ctx, params)
	initial := chain.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount
	const interval = mintmod.HarvestInterval
	check := func(height int64, elapsed time.Duration, issued int64) {
		t.Helper()
		ctx = ctx.WithBlockHeight(height).WithBlockTime(start.Add(elapsed))
		chain.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
		require.Equal(t, initial.AddRaw(issued), chain.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount)
	}
	check(interval, 24*time.Hour, 103) // The native scheme closes day 32.
	ctx = ctx.WithBlockHeight(interval + 1).WithBlockTime(start.Add(30 * time.Hour))
	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	check(2*interval, 36*time.Hour, 103+51) // Half of day 33 since its start.
	check(3*interval, 48*time.Hour, 2*103)  // The contract closes day 33.
	chain, ctx = restoreUpgradeTestGenesis(t, chain, ctx.WithBlockTime(start.Add(54*time.Hour)))
	check(4*interval, 60*time.Hour, 2*103+51)
	check(5*interval, 72*time.Hour, 3*103)
	check(5*interval+1, 96*time.Hour, 4*103) // A close between harvests.
	state, err := chain.InflationKeeper.ContractState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, state.Period)
	require.EqualValues(t, 2, state.SkippedEpochs)
}

// TestMintPaysActivationDayAfterAllCallsFail upgrades at midday and makes every
// contract call fail until the next day. That call must still pay the whole
// activation day.
func TestMintPaysActivationDayAfterAllCallsFail(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	start := ctx.BlockTime()
	// Day 32 runs from start to start + 24h.
	seedMintBoundary(t, chain, ctx.WithBlockTime(start.Add(24*time.Hour)))
	params := chain.InflationKeeper.GetParams(ctx)
	// 3,090 unibi per period, 103 per day.
	params.PolynomialFactors = []sdkmath.LegacyDec{sdkmath.LegacyMustNewDecFromStr("0.003090")}
	chain.InflationKeeper.Params.Set(ctx, params)
	initial := chain.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount
	const interval = mintmod.HarvestInterval
	check := func(height int64, elapsed time.Duration, issued int64) {
		t.Helper()
		ctx = ctx.WithBlockHeight(height).WithBlockTime(start.Add(elapsed))
		chain.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
		require.Equal(t, initial.AddRaw(issued), chain.BankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount)
	}
	registerMintUpgrade(chain)
	require.NoError(t, chain.UpgradeKeeper.ScheduleUpgrade(ctx, upgradetypes.Plan{
		Name: upgrades.UpgradeMintWasm.UpgradeName, Height: interval + 1,
	}))
	check(interval+1, 12*time.Hour, 0)
	addr, active := chain.InflationKeeper.ContractAddr(ctx)
	require.True(t, active)

	// The contract rejects its caller while the stored adapter is wrong.
	store := ctx.KVStore(chain.GetKey(wasmtypes.StoreKey))
	key := append(wasmtypes.GetContractStorePrefix(addr), []byte("adapter")...)
	adapter := store.Get(key)
	require.NotEmpty(t, adapter)
	store.Set(key, []byte(`"nobody"`))
	check(2*interval, 18*time.Hour, 0)
	check(2*interval+1, 24*time.Hour, 0) // The close of day 32 fails.
	store.Set(key, adapter)

	check(3*interval, 36*time.Hour, 103+51) // All of day 32 and half of day 33.
	check(4*interval, 48*time.Hour, 2*103)
	state, err := chain.InflationKeeper.ContractState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, state.Period)
	require.EqualValues(t, 2, state.SkippedEpochs)
}

// TestEpochsBeginBlockBeforeMint pins the order the harvest relies on: it
// reads the day epoch after epochs has rolled it, or it would harvest the old day.
func TestEpochsBeginBlockBeforeMint(t *testing.T) {
	chain, _ := testapp.NewNibiruTestAppAndContext()
	order := chain.ModuleManager.OrderBeginBlockers
	epochsAt, mintAt := slices.Index(order, epochs.ModuleName), slices.Index(order, mint.ModuleName)
	require.NotEqual(t, -1, epochsAt)
	require.NotEqual(t, -1, mintAt)
	require.Less(t, epochsAt, mintAt)
}
