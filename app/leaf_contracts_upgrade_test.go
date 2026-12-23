package app_test

import (
	"crypto/sha256"
	"testing"
	"time"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	tftypes "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
)

type leafView struct {
	Active []bool
	Mint   []any
	Epochs any
	Sudo   *sudo.GenesisState
	Denoms []string
	Admin  string
}

func leafState(t *testing.T, chain *app.NibiruApp, ctx sdk.Context, creator string) leafView {
	t.Helper()
	var active []bool
	for _, role := range []string{"x/sudo", "x/epochs", "x/mint", "x/tokenfactory"} {
		_, ok := chain.WasmKeeper.XContract(ctx, role)
		active = append(active, ok)
	}
	q := chain.TokenFactoryKeeper.Querier()
	denoms, err := q.Denoms(sdk.WrapSDKContext(ctx), &tftypes.QueryDenomsRequest{Creator: creator})
	require.NoError(t, err)
	require.Len(t, denoms.Denoms, 1)
	info, err := q.DenomInfo(sdk.WrapSDKContext(ctx), &tftypes.QueryDenomInfoRequest{Denom: denoms.Denoms[0]})
	require.NoError(t, err)
	return leafView{
		Active: active,
		Mint:   mintQueries(t, chain, ctx),
		Epochs: chain.EpochsKeeper.AllEpochInfos(ctx),
		Sudo:   chain.SudoKeeper.ExportGenesis(ctx),
		Denoms: denoms.Denoms,
		Admin:  info.Admin,
	}
}

// TestLeafContractsUpgrade runs the x-leaf-wasm plan on a mainnet chain ID,
// where the Wasm deployer guard reads x/sudo while the other contracts are
// uploaded. All four contracts must hold the native state, and keep it after
// a genesis export and import and after a restart from the same database.
func TestLeafContractsUpgrade(t *testing.T) {
	db := tmdb.NewMemDB()
	chain, _ := testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
	ctx := testapp.NewContext(chain).WithBlockTime(time.Unix(1_800_000_000, 0).UTC()).
		WithChainID(appconst.SDK_CHAIN_ID_MAINNET)
	seedMintBoundary(t, chain, ctx)
	root, err := chain.SudoKeeper.GetRootAddr(ctx)
	require.NoError(t, err)
	_, err = chain.TokenFactoryKeeper.CreateDenom(ctx, &tftypes.MsgCreateDenom{Sender: root.String(), Subdenom: "leaf"})
	require.NoError(t, err)

	// Accept an existing empty account at a system contract address: coins
	// sent to the predicted addresses before the upgrade stay there.
	funded := []sdk.AccAddress{
		leafPredicted(chain.SudoKeeper.Contract()),
		leafPredicted(chain.EpochsKeeper.Contract()),
		leafPredicted(chain.InflationKeeper.Contract()),
	}
	gift := sdk.NewCoins(sdk.NewInt64Coin("unibi", 7_654_321))
	for _, addr := range funded {
		require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, addr, gift))
	}

	before := leafState(t, chain, ctx, root.String())
	require.Equal(t, []bool{false, false, false, false}, before.Active)
	plan := upgradetypes.Plan{Name: upgrades.UpgradeLeafContracts.UpgradeName, Height: ctx.BlockHeight()}
	require.NoError(t, chain.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
	chain.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})

	after := leafState(t, chain, ctx, root.String())
	require.Equal(t, []bool{true, true, true, true}, after.Active)
	require.Equal(t, before.Sudo, after.Sudo)
	require.Equal(t, before.Denoms, after.Denoms)
	require.Equal(t, before.Admin, after.Admin)
	_, err = chain.SudoKeeper.Sudoers.Get(ctx)
	require.Error(t, err, "the native sudo policy moved into x-sudo")
	for _, addr := range funded {
		require.NotNil(t, chain.WasmKeeper.GetContractInfo(ctx, addr), addr.String())
		require.Equal(t, gift, chain.BankKeeper.GetAllBalances(ctx, addr))
	}

	imported, importedCtx := restoreUpgradeTestGenesis(t, chain, ctx)
	require.Equal(t, after, leafState(t, imported, importedCtx, root.String()))

	chain.EndBlock(sdk.RequestEndBlock{Height: ctx.BlockHeight()})
	chain.Commit()
	restarted := app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{})
	restartedCtx, err := restarted.CreateQueryContext(0, false)
	require.NoError(t, err)
	require.Equal(t, after, leafState(t, restarted, restartedCtx, root.String()))
}

func leafPredicted[S xcontract.State](c xcontract.Contract[S]) sdk.AccAddress {
	hash := sha256.Sum256(c.Code)
	return wasmkeeper.BuildContractAddressPredictable(hash[:], c.Creator, []byte(c.Label), nil)
}
