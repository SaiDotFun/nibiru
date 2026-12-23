package app_test

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
)

const postActivationBlocks = 60

// TestStakingFamilyBlocksAfterActivation runs blocks after the staking family
// activates. From one history, a native branch keeps the Go modules and a
// contract branch runs app.ActivateStakingFamily, m4's upgrade handler body
// (staking, slashing, distribution and gov, Go records deleted). Both
// branches then get the same blocks through the app's BeginBlocker and
// EndBlocker: fees to distribute, val2 absent until it is jailed for
// downtime and later unjailed, and messages through the app's router (a
// delegation, an undelegation, a redelegation, a reward withdrawal). After
// every block the validator updates, the bank balances the modules move and
// the contracts' state must equal the native branch. The first divergence
// ends the run. M2_BLOCKS_RESULTS names a JSON file for the results.
func TestStakingFamilyBlocksAfterActivation(t *testing.T) {
	all := map[string]any{}
	for _, unjail := range []bool{true, false} {
		name := map[bool]string{true: "with_unjail", false: "without_unjail"}[unjail]
		t.Run(name, func(t *testing.T) { all[name] = runFamilyBlocks(t, unjail) })
	}
	if path := os.Getenv("M2_BLOCKS_RESULTS"); path != "" {
		bz, err := json.MarshalIndent(all, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, bz, 0o644))
	}
}

// runFamilyBlocks runs the scenario; without unjail, val2 stays jailed.
func runFamilyBlocks(t *testing.T, unjail bool) map[string]any {
	nibiru, _ := testapp.NewNibiruTestAppPreXConsensus()
	ctx := stakingHistory(t, nibiru)

	goCtx, _ := ctx.CacheContext()
	wasmCtx, _ := ctx.CacheContext()
	// m4's upgrade handler body, with the contracts embedded in app/stakingnet.
	require.NoError(t, nibiru.ActivateStakingFamily(wasmCtx))
	addrOf := func(role string) sdk.AccAddress {
		a, active := nibiru.WasmKeeper.XContract(wasmCtx, role)
		require.True(t, active, role)
		return a
	}
	stakingAddr, slashAddr, distrAddr := addrOf("x/staking"), addrOf("x/slashing"), addrOf("x/distribution")
	_, active := nibiru.WasmKeeper.XContract(goCtx, "x/staking")
	require.False(t, active)

	sp := nibiru.StakingKeeper.GetParams(goCtx)
	vals := nibiru.StakingKeeper.GetAllValidators(goCtx)
	require.GreaterOrEqual(t, len(vals), 2)
	_, delegators := testutil.PrivKeyAddressPairs(100) // funded by the history
	val1, val2 := vals[0].GetOperator(), absentValidator(t, nibiru, goCtx)
	if val1.Equals(val2) {
		val1 = vals[1].GetOperator()
	}
	v2, _ := nibiru.StakingKeeper.GetValidator(goCtx, val2)
	cons2, err := v2.GetConsAddr()
	require.NoError(t, err)
	bond := func(amount int64) sdk.Coin { return sdk.NewInt64Coin(sp.BondDenom, amount) }

	// Messages by block index, delivered to both branches.
	msgs := map[int][]sdk.Msg{
		3:  {stakingtypes.NewMsgDelegate(delegators[0], val1, bond(2_000_000))},
		6:  {stakingtypes.NewMsgUndelegate(delegators[0], val1, bond(500_000))},
		9:  {stakingtypes.NewMsgBeginRedelegate(delegators[1], val2, val1, bond(100_000))},
		12: {distrtypes.NewMsgWithdrawDelegatorReward(delegators[2], val2)},
	}
	accounts := []sdk.AccAddress{
		authtypes.NewModuleAddress(stakingtypes.BondedPoolName),
		authtypes.NewModuleAddress(stakingtypes.NotBondedPoolName),
		authtypes.NewModuleAddress(distrtypes.ModuleName),
		authtypes.NewModuleAddress(authtypes.FeeCollectorName),
		sdk.AccAddress(val1), sdk.AccAddress(val2),
	}
	accounts = append(accounts, delegators[:10]...)

	type divergence struct {
		Block  int64  `json:"block"`
		Area   string `json:"area"`
		Detail string `json:"detail"`
	}
	var (
		first     *divergence
		jailedAt  int64
		unjailed  int64
		updates   int
		run       int
		checked   = map[string]int{}
		blockTime = ctx.BlockTime()
		height    = ctx.BlockHeight()
	)
	diverge := func(block int64, area, format string, args ...any) {
		if first == nil {
			first = &divergence{block, area, fmt.Sprintf(format, args...)}
		}
	}

	for i := 1; i <= postActivationBlocks && first == nil; i++ {
		height++
		blockTime = blockTime.Add(5 * time.Second)
		votes, proposer := blockVotes(t, nibiru, goCtx, cons2, unjailed == 0)
		if unjail && jailedAt != 0 && unjailed == 0 && blockTime.After(jailedUntil(nibiru, goCtx, cons2)) {
			msgs[i] = append(msgs[i], slashingtypes.NewMsgUnjail(val2))
		}
		var ends [2]sdk.ResponseEndBlock
		var errs [2][]error
		for b, branch := range []*sdk.Context{&goCtx, &wasmCtx} {
			header := tmproto.Header{ChainID: ctx.ChainID(), Height: height, Time: blockTime, ProposerAddress: proposer}
			c := branch.WithBlockHeader(header).WithBlockHeight(height).WithBlockTime(blockTime).WithEventManager(sdk.NewEventManager())
			require.NoError(t, testapp.FundModuleAccount(nibiru.BankKeeper, c, authtypes.FeeCollectorName, sdk.NewCoins(bond(1_000_003))))
			nibiru.BeginBlocker(c, sdk.RequestBeginBlock{Header: header, LastCommitInfo: abci.CommitInfo{Votes: votes}})
			for _, msg := range msgs[i] {
				errs[b] = append(errs[b], deliver(nibiru, c, msg))
			}
			ends[b] = nibiru.EndBlocker(c, sdk.RequestEndBlock{Height: height})
			*branch = c
		}
		run = i
		if fmt.Sprint(errs[0]) != fmt.Sprint(errs[1]) {
			diverge(height, "messages", "Go %v, contract %v", errs[0], errs[1])
		}
		for _, err := range errs[0] {
			require.NoError(t, err, "block %d: native message failed; the scenario is wrong", height)
		}
		checked["validator updates"]++
		if !reflect.DeepEqual(ends[0].ValidatorUpdates, ends[1].ValidatorUpdates) {
			diverge(height, "validator updates", "Go %v, contract %v", ends[0].ValidatorUpdates, ends[1].ValidatorUpdates)
		}
		updates += len(ends[0].ValidatorUpdates)
		for _, a := range accounts {
			checked["balances"]++
			g, w := nibiru.BankKeeper.GetAllBalances(goCtx, a), nibiru.BankKeeper.GetAllBalances(wasmCtx, a)
			if !g.IsEqual(w) {
				diverge(height, "balances", "%s: Go %s, contract %s", a, g, w)
			}
		}
		check := familyCheck{failures: map[string]string{}, checked: map[string]int{}}
		compareStaking(t, &check, nibiru, goCtx, wasmCtx, stakingAddr)
		compareSlashing(&check, nibiru, goCtx, wasmCtx, slashAddr)
		compareDistribution(&check, nibiru, goCtx, wasmCtx, distrAddr)
		for c, n := range check.checked {
			checked[c] += n
		}
		for c, failure := range check.failures {
			diverge(height, c, "%s", failure)
		}
		v, _ := nibiru.StakingKeeper.GetValidator(goCtx, val2)
		if v.Jailed && jailedAt == 0 {
			jailedAt = height
		}
		if !v.Jailed && jailedAt != 0 && unjailed == 0 {
			unjailed = height
		}
	}

	results := map[string]any{
		"blocks_run": run, "first_divergence": first, "checked": checked,
		"val2_jailed_at": jailedAt, "val2_unjailed_at": unjailed,
		"validator_updates": updates, "start_height": ctx.BlockHeight(),
	}
	t.Logf("results: %+v", results)
	if first != nil {
		t.Errorf("first divergence at block %d (%s): %s", first.Block, first.Area, first.Detail)
		return results
	}
	require.Equal(t, postActivationBlocks, run)
	require.NotZero(t, jailedAt, "val2 must be jailed for downtime during the run")
	if unjail {
		require.NotZero(t, unjailed, "val2 must be unjailed during the run")
	}
	require.Positive(t, updates)

	// Negative control: a delegation on the native branch only is caught.
	_, err = nibiru.MsgServiceRouter().Handler(msgs[3][0])(goCtx, msgs[3][0])
	require.NoError(t, err)
	control := familyCheck{failures: map[string]string{}, checked: map[string]int{}}
	compareStaking(t, &control, nibiru, goCtx, wasmCtx, stakingAddr)
	require.NotEmpty(t, control.failures["x-staking"])
	return results
}

// absentValidator is the validator the history let miss blocks: the one
// with a signing info and a nonzero missed counter.
func absentValidator(t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context) sdk.ValAddress {
	for _, v := range nibiru.StakingKeeper.GetAllValidators(ctx) {
		cons, err := v.GetConsAddr()
		require.NoError(t, err)
		info, found := nativeSlashing(nibiru).GetValidatorSigningInfo(ctx, cons)
		if found && info.MissedBlocksCounter > 0 {
			return v.GetOperator()
		}
	}
	t.Fatal("history left no validator with missed blocks")
	return nil
}

// blockVotes builds the last commit from the native branch's bonded set.
// Validators without a signing info are left out, as in the history. The
// absent validator misses the block while absentNow is true.
func blockVotes(t *testing.T, nibiru *app.NibiruApp, ctx sdk.Context, absent sdk.ConsAddress, absentNow bool) ([]abci.VoteInfo, []byte) {
	var votes []abci.VoteInfo
	var proposer []byte
	for _, v := range nibiru.StakingKeeper.GetLastValidators(ctx) {
		cons, err := v.GetConsAddr()
		require.NoError(t, err)
		if !nativeSlashing(nibiru).HasValidatorSigningInfo(ctx, cons) {
			continue
		}
		flag := tmproto.BlockIDFlagCommit
		if cons.Equals(absent) && absentNow {
			flag = tmproto.BlockIDFlagAbsent
		} else if proposer == nil {
			proposer = cons
		}
		votes = append(votes, abci.VoteInfo{
			Validator:   abci.Validator{Address: cons, Power: v.GetConsensusPower(nibiru.StakingKeeper.PowerReduction(ctx))},
			BlockIdFlag: flag,
		})
	}
	return votes, proposer
}

func jailedUntil(nibiru *app.NibiruApp, ctx sdk.Context, cons sdk.ConsAddress) time.Time {
	info, _ := nativeSlashing(nibiru).GetValidatorSigningInfo(ctx, cons)
	return info.JailedUntil
}

// deliver runs one message in its own cache, as baseapp does: a panic
// becomes an error and nothing is written.
func deliver(nibiru *app.NibiruApp, ctx sdk.Context, msg sdk.Msg) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	cache, commit := ctx.CacheContext()
	if _, err = nibiru.MsgServiceRouter().Handler(msg)(cache, msg); err == nil {
		commit()
	}
	return err
}
