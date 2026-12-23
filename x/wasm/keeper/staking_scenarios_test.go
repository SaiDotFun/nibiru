package keeper

// Blocks that are not steady state, for the staking family as Go modules and
// as contracts: power changes, missed votes, a downtime slash, a double-sign
// slash, and mature unbonding and redelegation queues. Each scenario brings
// both sides to the same state, then runs its block on throwaway branches of
// that state, so a one-time event can be timed many times.
//
// Same contracts and variables as staking_bench_test.go, then:
//
//	go test ./x/wasm/keeper -run TestStakingScenarios -v

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

const scenarioReps = 50

type blockOp = func(sb *stakingBench, ctx sdk.Context) error

type stakingScenario struct {
	name  string
	setup stakingSetup
	// prepare runs blocks on both sides before the measured one.
	prepare func(tb testing.TB, sb *stakingBench)
	// check runs once after each side's measured block, on its branch.
	native, contract, checkNative, checkContract blockOp
}

// votesMissing returns this block's votes with the first `missing`
// validators absent.
func (sb *stakingBench) votesMissing(missing int) []abci.VoteInfo {
	votes := sb.votes()
	for i := range missing {
		votes[i].BlockIdFlag = tmproto.BlockIDFlagAbsent
	}
	return votes
}

func (sb *stakingBench) goSlashingBlock(ctx sdk.Context, missing int) {
	slashing.BeginBlocker(ctx, sdk.RequestBeginBlock{LastCommitInfo: abci.CommitInfo{Votes: sb.votesMissing(missing)}}, sb.slashing)
}

func (sb *stakingBench) contractSlashingBlock(ctx sdk.Context, missing int, evidence []any) error {
	votes := make([]any, len(sb.vals))
	for i, v := range sb.vals {
		votes[i] = map[string]any{"address": []byte(v.cons), "power": fmt.Sprint(v.power), "signed": i >= missing}
	}
	maxAge := map[string]any{"blocks": "100000", "duration_ns": fmt.Sprint((48 * time.Hour).Nanoseconds())}
	return sb.sudo(ctx, sb.xSlashing, map[string]any{"begin_block": map[string]any{
		"votes": votes, "evidence": evidence, "evidence_max_age": maxAge,
	}})
}

// lockstepSlashing runs n blocks in which both slashing sides see the same
// votes.
func (sb *stakingBench) lockstepSlashing(tb testing.TB, n, missing int) {
	tb.Helper()
	for range n {
		_, err := sb.runBlock(func(sb *stakingBench, ctx sdk.Context) error {
			sb.goSlashingBlock(ctx, missing)
			return sb.contractSlashingBlock(ctx, missing, []any{})
		})
		require.NoError(tb, err)
	}
}

func (sb *stakingBench) goJailed(ctx sdk.Context, v benchValidator) error {
	if !sb.keepers.StakingKeeper.Validator(ctx, v.operator).IsJailed() {
		return fmt.Errorf("go validator %s not jailed", v.operator)
	}
	return nil
}

func (sb *stakingBench) contractJailed(ctx sdk.Context, v benchValidator) error {
	resp, err := sb.keepers.WasmKeeper.QuerySmart(ctx, sb.xStaking,
		[]byte(fmt.Sprintf(`{"validator":{"operator":%q}}`, v.operator.String())))
	if err != nil {
		return err
	}
	var got struct{ Jailed bool }
	if err := json.Unmarshal(resp, &got); err != nil || !got.Jailed {
		return fmt.Errorf("contract validator not jailed: %s", resp)
	}
	return nil
}

func stakingScenarios() []stakingScenario {
	const queueEntries = 100
	queueDelegator := func(tb testing.TB, i int) sdk.AccAddress { return DeterministicAccountAddress(tb, byte(100+i)) }
	return []stakingScenario{
		{
			// 21 delegations, one per validator, then the EndBlock that
			// returns 21 power updates.
			name: "power_changes_21",
			native: func(sb *stakingBench, ctx sdk.Context) error {
				msgs := stakingkeeper.NewMsgServerImpl(sb.keepers.StakingKeeper)
				for _, v := range sb.vals {
					msg := stakingtypes.NewMsgDelegate(sb.funder, v.operator, sdk.NewInt64Coin("stake", 1_000_000_000))
					if _, err := msgs.Delegate(ctx, msg); err != nil {
						return err
					}
				}
				if n := len(staking.EndBlocker(ctx, sb.keepers.StakingKeeper)); n != benchValidators {
					return fmt.Errorf("%d validator updates", n)
				}
				return nil
			},
			contract: func(sb *stakingBench, ctx sdk.Context) error {
				for _, v := range sb.vals {
					msg := fmt.Sprintf(`{"delegate":{"validator":%q,"amount":{"denom":"stake","amount":"1000000000"}}}`, v.operator.String())
					if _, err := sb.keepers.ContractKeeper.Execute(ctx, sb.xStaking, sb.funder, []byte(msg), nil); err != nil {
						return err
					}
				}
				data, err := sb.keepers.WasmKeeper.Sudo(ctx, sb.xStaking, []byte(`{"end_block":{}}`))
				if err == nil && len(data) == 0 {
					err = fmt.Errorf("no validator updates")
				}
				return err
			},
		},
		{
			name:     "five_missed",
			native:   func(sb *stakingBench, ctx sdk.Context) error { sb.goSlashingBlock(ctx, 5); return nil },
			contract: func(sb *stakingBench, ctx sdk.Context) error { return sb.contractSlashingBlock(ctx, 5, []any{}) },
		},
		{
			// A 10-block window allows 5 misses. Validator 0 misses 5 blocks
			// after the window fills; the measured block is its sixth miss.
			name: "downtime_slash_jail",
			setup: stakingSetup{slashParams: func(p *slashingtypes.Params) {
				p.SignedBlocksWindow = 10
				p.MinSignedPerWindow = sdk.NewDecWithPrec(5, 1)
			}},
			prepare: func(tb testing.TB, sb *stakingBench) {
				sb.lockstepSlashing(tb, 5, 0)
				sb.lockstepSlashing(tb, 5, 1)
			},
			native:        func(sb *stakingBench, ctx sdk.Context) error { sb.goSlashingBlock(ctx, 1); return nil },
			contract:      func(sb *stakingBench, ctx sdk.Context) error { return sb.contractSlashingBlock(ctx, 1, []any{}) },
			checkNative:   func(sb *stakingBench, ctx sdk.Context) error { return sb.goJailed(ctx, sb.vals[0]) },
			checkContract: func(sb *stakingBench, ctx sdk.Context) error { return sb.contractJailed(ctx, sb.vals[0]) },
		},
		{
			// Validator 0 signed twice in the previous block: slash, jail
			// and tombstone, alongside the usual 21 votes.
			name: "double_sign_slash",
			native: func(sb *stakingBench, ctx sdk.Context) error {
				sb.goSlashingBlock(ctx, 0)
				v := sb.vals[0]
				evidence.BeginBlocker(ctx, sdk.RequestBeginBlock{ByzantineValidators: []abci.Misbehavior{{
					Type: abci.MisbehaviorType_DUPLICATE_VOTE, Validator: abci.Validator{Address: v.cons, Power: v.power},
					Height: ctx.BlockHeight() - 1, Time: ctx.BlockTime().Add(-2 * time.Second),
				}}}, *sb.evidence)
				return nil
			},
			contract: func(sb *stakingBench, ctx sdk.Context) error {
				v := sb.vals[0]
				return sb.contractSlashingBlock(ctx, 0, []any{map[string]any{
					"consensus_address": []byte(v.cons), "height": fmt.Sprint(ctx.BlockHeight() - 1),
					"time_ns": fmt.Sprint(ctx.BlockTime().Add(-2 * time.Second).UnixNano()), "power": fmt.Sprint(v.power),
				}})
			},
			checkNative: func(sb *stakingBench, ctx sdk.Context) error {
				if !sb.slashing.IsTombstoned(ctx, sb.vals[0].cons) {
					return fmt.Errorf("go validator not tombstoned")
				}
				return sb.goJailed(ctx, sb.vals[0])
			},
			checkContract: func(sb *stakingBench, ctx sdk.Context) error { return sb.contractJailed(ctx, sb.vals[0]) },
		},
		{
			// 100 unbonding delegations and 100 redelegations mature in one
			// EndBlock, m9's per-queue cap.
			name: "mature_100_unbond_100_redelegate",
			setup: stakingSetup{beforeCopy: func(tb testing.TB, sb *stakingBench) {
				ctx, msgs := sb.ctx, stakingkeeper.NewMsgServerImpl(sb.keepers.StakingKeeper)
				for i := range queueEntries {
					d := queueDelegator(tb, i)
					src, dst := sb.vals[i%benchValidators].operator, sb.vals[(i+1)%benchValidators].operator
					fundAccounts(tb, ctx, sb.keepers.AccountKeeper, sb.keepers.BankKeeper, d, sdk.NewCoins(sdk.NewInt64Coin("stake", 2_000_000)))
					_, err := msgs.Delegate(ctx, stakingtypes.NewMsgDelegate(d, src, sdk.NewInt64Coin("stake", 2_000_000)))
					require.NoError(tb, err)
					_, err = msgs.Undelegate(ctx, stakingtypes.NewMsgUndelegate(d, src, sdk.NewInt64Coin("stake", 1_000_000)))
					require.NoError(tb, err)
					_, err = msgs.BeginRedelegate(ctx, stakingtypes.NewMsgBeginRedelegate(d, src, dst, sdk.NewInt64Coin("stake", 1_000_000)))
					require.NoError(tb, err)
				}
				// Settle the power changes now, so the measured block only
				// finishes the queues.
				staking.EndBlocker(ctx, sb.keepers.StakingKeeper)
			}},
			native: func(sb *stakingBench, ctx sdk.Context) error {
				staking.EndBlocker(ctx, sb.keepers.StakingKeeper)
				return nil
			},
			contract: func(sb *stakingBench, ctx sdk.Context) error {
				return sb.sudo(ctx, sb.xStaking, map[string]any{"end_block": map[string]any{}})
			},
			checkNative: func(sb *stakingBench, ctx sdk.Context) error {
				sk := sb.keepers.StakingKeeper
				for i := range queueEntries {
					d, v := queueDelegator(nil, i), sb.vals[i%benchValidators]
					if _, found := sk.GetUnbondingDelegation(ctx, d, v.operator); found {
						return fmt.Errorf("go unbonding %d still pending", i)
					}
					if _, found := sk.GetRedelegation(ctx, d, v.operator, sb.vals[(i+1)%benchValidators].operator); found {
						return fmt.Errorf("go redelegation %d still pending", i)
					}
				}
				return nil
			},
			checkContract: func(sb *stakingBench, ctx sdk.Context) error {
				// Each finished unbonding pays its delegator back.
				if sb.effects < queueEntries {
					return fmt.Errorf("contract applied %d effects, want at least %d", sb.effects, queueEntries)
				}
				return nil
			},
		},
	}
}

type scenarioCost struct {
	opCost
	median  time.Duration
	effects int
}

// branchCost runs op on throwaway branches of the current state: twice with
// the counters on, then scenarioReps times for time.
func (sb *stakingBench) branchCost(tb testing.TB, op, check blockOp) scenarioCost {
	tb.Helper()
	var ops storeOps
	sb.keepers.MultiStore.SetTracer(&ops)
	*sb.n, sb.effects = crossings{}, 0
	gm := storetypes.NewInfiniteGasMeter()
	ctx, _ := sb.ctx.WithGasMeter(gm).CacheContext()
	require.NoError(tb, op(sb, ctx))
	cost := scenarioCost{opCost: opCost{Gas: gm.GasConsumed(), Cross: *sb.n, Store: ops}, effects: sb.effects}
	if check != nil {
		require.NoError(tb, check(sb, ctx))
	}
	// Writes reach the tracer only when a cache flushes. A second pass
	// flushes into a throwaway branch; its reads pass two traced layers, so
	// only its writes count.
	ops = storeOps{}
	branch, _ := sb.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()).CacheContext()
	inner, write := branch.CacheContext()
	require.NoError(tb, op(sb, inner))
	write()
	sb.keepers.MultiStore.SetTracer(nil)
	cost.Store.Writes, cost.Store.Deletes = ops.Writes, ops.Deletes
	times := make([]time.Duration, scenarioReps)
	for i := range times {
		ctx, _ := sb.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()).CacheContext()
		start := time.Now()
		require.NoError(tb, op(sb, ctx))
		times[i] = time.Since(start)
	}
	slices.Sort(times)
	cost.median = times[len(times)/2]
	return cost
}

// TestStakingScenarios logs, for each scenario and side, the median time of
// the measured block and its gas, crossings, store access and staking
// effects.
func TestStakingScenarios(t *testing.T) {
	info, err := wasmvm.LibwasmvmBuildInfo()
	require.NoError(t, err)
	t.Logf("libwasmvm %s compiler=%s %s", info.Version, info.Compiler, info.CompilerVersion)
	require.Equal(t, "cranelift", info.Compiler, "time only Cranelift")
	for _, sc := range stakingScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			sb := newStakingBench(t, sc.setup)
			if sc.prepare != nil {
				sc.prepare(t, sb)
			}
			// Both sides run the same next block.
			sb.ctx = sb.ctx.WithBlockHeight(sb.ctx.BlockHeight() + 1).WithBlockTime(sb.ctx.BlockTime().Add(2 * time.Second))
			for _, side := range []struct {
				name      string
				op, check blockOp
			}{{"go", sc.native, sc.checkNative}, {"contract", sc.contract, sc.checkContract}} {
				c := sb.branchCost(t, side.op, side.check)
				t.Logf("%-34s %-8s %7.0fus gas=%-7d vm=%-3d cb=%-4d r=%-4d w=%-4d effects=%d iter=%d",
					sc.name, side.name, float64(c.median.Microseconds()), c.Gas, c.Cross.VMCalls, c.Cross.callbacks(),
					c.Store.Reads, c.Store.Writes+c.Store.Deletes, c.effects, c.Store.IterSteps)
			}
		})
	}
}
