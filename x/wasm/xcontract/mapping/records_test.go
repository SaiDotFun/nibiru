package mapping_test

import (
	"encoding/binary"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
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

// TestRecordsAfterBlocks builds history through real block processing:
// BeginBlock with votes (the second validator misses every third block),
// EndBlock maturing unbondings and ending proposals, and commits. It then
// maps every module, reconciles, and activates each through Records.
func TestRecordsAfterBlocks(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	// Work inside a real block so every write is committed.
	first := tmproto.Header{Height: nibiru.LastBlockHeight() + 1, Time: ctx.BlockTime(), ProposerAddress: ctx.BlockHeader().ProposerAddress}
	nibiru.BeginBlock(sdk.RequestBeginBlock{Header: first})
	ctx = nibiru.NewContext(false, first).WithBlockTime(first.Time)
	sp := nibiru.StakingKeeper.GetParams(ctx)
	sp.UnbondingTime = 40 * time.Second
	require.NoError(t, nibiru.StakingKeeper.SetParams(ctx, sp))
	gp := nibiru.GovKeeper.GetParams(ctx)
	short := 60 * time.Second
	gp.VotingPeriod, gp.MaxDepositPeriod = &short, &short
	require.NoError(t, nibiru.GovKeeper.SetParams(ctx, gp))
	populateInBlock = true // the blocks below run the EVM's EndBlock
	t.Cleanup(func() { populateInBlock = false })
	ctx, _, val2 := populate(t, nibiru, ctx)

	staking := stakingkeeper.NewMsgServerImpl(nibiru.StakingKeeper)
	bond := sp.BondDenom
	_, addrs := testutil.PrivKeyAddressPairs(200)
	v2, _ := nibiru.StakingKeeper.GetValidator(ctx, val2)
	cons2, err := v2.GetConsAddr()
	require.NoError(t, err)
	missed := 0
	for h := 0; h < 60; h++ {
		var votes []abci.VoteInfo
		for _, v := range nibiru.StakingKeeper.GetLastValidators(ctx) {
			cons, err := v.GetConsAddr()
			require.NoError(t, err)
			// The test genesis validator has no signing info; a chain always does.
			if !slashing(nibiru).HasValidatorSigningInfo(ctx, cons) {
				continue
			}
			flag := tmproto.BlockIDFlagCommit
			if cons.Equals(cons2) && h%3 == 0 {
				flag = tmproto.BlockIDFlagAbsent
				missed++
			}
			votes = append(votes, abci.VoteInfo{
				Validator:   abci.Validator{Address: cons, Power: v.GetConsensusPower(nibiru.StakingKeeper.PowerReduction(ctx))},
				BlockIdFlag: flag,
			})
		}
		nibiru.EndBlock(sdk.RequestEndBlock{Height: nibiru.LastBlockHeight() + 1})
		nibiru.Commit()
		header := tmproto.Header{Height: nibiru.LastBlockHeight() + 1, Time: ctx.BlockTime().Add(5 * time.Second)}
		nibiru.BeginBlock(sdk.RequestBeginBlock{Header: header, LastCommitInfo: abci.CommitInfo{Votes: votes}})
		ctx = nibiru.NewContext(false, header).WithBlockTime(header.Time)

		for _, a := range addrs[h%20*10 : h%20*10+10] {
			if h >= 20 {
				break
			}
			val := v2.GetOperator()
			require.NoError(t, testapp.FundAccount(nibiru.BankKeeper, ctx, a, sdk.NewCoins(sdk.NewInt64Coin(bond, 10_000_000))))
			_, err := staking.Delegate(ctx, stakingtypes.NewMsgDelegate(a, val, sdk.NewInt64Coin(bond, 1_000_000)))
			require.NoError(t, err)
			_, err = staking.Undelegate(ctx, stakingtypes.NewMsgUndelegate(a, val, sdk.NewInt64Coin(bond, 300_000)))
			require.NoError(t, err)
		}
	}
	require.Greater(t, missed, 10)
	p1, _ := nibiru.GovKeeper.GetProposal(ctx, 1)
	_, p2found := nibiru.GovKeeper.GetProposal(ctx, 2)
	t.Logf("after 60 blocks: proposal 1 %s, proposal 2 present %v, %d votes missed by %s",
		p1.Status, p2found, missed, val2)

	report, err := mapping.Verify(stores(nibiru, ctx), nil)
	require.NoError(t, err)
	t.Logf("missed slots carried: %d, unbonding tokens: %s", report.Slashing.MissedSlots, report.Staking.NotBonded)

	key := nibiru.UnsafeFindStoreKey
	for _, mod := range []struct {
		name    string
		records mapping.RecordsFunc
	}{
		{"bank", mapping.BankRecords(key("bank"), nil)},
		{"staking", mapping.StakingRecords(key("staking"))},
		{"slashing", mapping.SlashingRecords(key("slashing"))},
		{"distribution", mapping.DistributionRecords(key("distribution"), bond)},
		{"gov", mapping.GovRecords(key("gov"))},
		{"tokenfactory", mapping.TokenFactoryRecords(key("tokenfactory"), key("bank"))},
	} {
		count := 0
		start := time.Now()
		require.NoError(t, mod.records(ctx, func(_, _ []byte) error { count++; return nil }))
		walk := time.Since(start)
		c := xcontract.Contract[xcontract.None]{
			Wasm: &nibiru.WasmKeeper, Role: "x/m16_" + mod.name, Label: "x-m16-" + mod.name,
			Creator: authtypes.NewModuleAddress("x-m16-" + mod.name),
			Code:    wasmtestdata.ReflectContractWasm, Store: key(mod.name), Records: mod.records,
		}
		start = time.Now()
		require.NoError(t, c.Activate(ctx), mod.name)
		t.Logf("%-12s %5d records, walk %v, activate %v", mod.name, count, walk, time.Since(start))
	}
}

// TestBankActivationScale activates x-bank's records for M16_BANK_ACCOUNTS
// funded accounts and logs time and peak heap: xcontract keeps every
// imported record in the cache store until commit and reads each back.
func TestBankActivationScale(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("M16_BANK_ACCOUNTS"))
	if n == 0 {
		t.Skip("set M16_BANK_ACCOUNTS")
	}
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	coin := sdk.NewInt64Coin("unibi", 7)
	require.NoError(t, nibiru.BankKeeper.MintCoins(ctx, mint.ModuleName, sdk.NewCoins(sdk.NewInt64Coin("unibi", 7*int64(n)))))
	for i := range n {
		addr := sdk.AccAddress(binary.BigEndian.AppendUint64([]byte("m16-scale-acct"), uint64(i)))
		require.NoError(t, nibiru.BankKeeper.SendCoinsFromModuleToAccount(ctx, mint.ModuleName, addr, sdk.NewCoins(coin)))
	}
	key := nibiru.UnsafeFindStoreKey("bank")
	records := mapping.BankRecords(key, nil)
	count := 0
	require.NoError(t, records(ctx, func(_, _ []byte) error { count++; return nil }))

	runtime.GC()
	var base, ms runtime.MemStats
	runtime.ReadMemStats(&base)
	peak := base.HeapInuse
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				runtime.ReadMemStats(&ms)
				peak = max(peak, ms.HeapInuse)
			}
		}
	}()
	start := time.Now()
	c := xcontract.Contract[xcontract.None]{
		Wasm: &nibiru.WasmKeeper, Role: "x/m16_bank", Label: "x-m16-bank",
		Creator: authtypes.NewModuleAddress("x-m16-bank"),
		Code:    wasmtestdata.ReflectContractWasm, Store: key, Records: records,
	}
	err := c.Activate(ctx)
	close(stop)
	<-done
	require.NoError(t, err)
	t.Logf("bank: %d accounts, %d records, activate %v, peak heap +%d MiB",
		n, count, time.Since(start), (peak-base.HeapInuse)>>20)
}
