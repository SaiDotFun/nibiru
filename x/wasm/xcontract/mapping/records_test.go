package mapping_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	wasmtestdata "github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// TestRecordsThroughXContract activates one stand-in contract per module
// through xcontract's Records path, which writes every record and reads each
// back with QueryRaw. The Go stores stay in place, so the Go modules keep
// running. Run with -v for records and time per module.
func TestRecordsThroughXContract(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	ctx, _, _ = populate(t, nibiru, ctx)

	// Several blocks of history: delegations, unbondings and missed votes.
	staking := stakingkeeper.NewMsgServerImpl(nibiru.StakingKeeper)
	bond := nibiru.StakingKeeper.BondDenom(ctx)
	vals := nibiru.StakingKeeper.GetAllValidators(ctx)
	_, addrs := testutil.PrivKeyAddressPairs(500)
	for i, a := range addrs {
		if i%50 == 0 {
			ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1).WithBlockTime(ctx.BlockTime().Add(5 * time.Second))
			nibiru.StakingKeeper.BlockValidatorUpdates(ctx)
		}
		val := vals[i%len(vals)].GetOperator()
		require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, a, sdk.NewCoins(sdk.NewInt64Coin(bond, 10_000_000))))
		_, err := staking.Delegate(ctx, stakingtypes.NewMsgDelegate(a, val, sdk.NewInt64Coin(bond, 1_000_000)))
		require.NoError(t, err)
		if i%7 == 0 {
			_, err = staking.Undelegate(ctx, stakingtypes.NewMsgUndelegate(a, val, sdk.NewInt64Coin(bond, 100_000)))
			require.NoError(t, err)
		}
	}

	key := nibiru.UnsafeFindStoreKey
	modules := []struct {
		name    string
		records mapping.RecordsFunc
	}{
		{"bank", mapping.BankRecords(key("bank"), nil)},
		{"staking", mapping.StakingRecords(key("staking"))},
		{"slashing", mapping.SlashingRecords(key("slashing"))},
		{"distribution", mapping.DistributionRecords(key("distribution"), bond)},
		{"gov", mapping.GovRecords(key("gov"))},
		{"tokenfactory", mapping.TokenFactoryRecords(key("tokenfactory"), key("bank"))},
	}
	for _, mod := range modules {
		count := 0
		require.NoError(t, mod.records(ctx, func(_, _ []byte) error { count++; return nil }))
		c := xcontract.Contract[xcontract.None]{
			Wasm:    &nibiru.WasmKeeper,
			Role:    "x/m16_" + mod.name,
			Label:   "x-m16-" + mod.name,
			Creator: authtypes.NewModuleAddress("x-m16-" + mod.name),
			Code:    wasmtestdata.ReflectContractWasm,
			Store:   key(mod.name),
			Records: mod.records,
		}
		start := time.Now()
		require.NoError(t, c.Activate(ctx), mod.name)
		t.Logf("%-12s %5d records, written and read back in %v", mod.name, count, time.Since(start))
		_, active := c.Addr(ctx)
		require.True(t, active)
	}
}
