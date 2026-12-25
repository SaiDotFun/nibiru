package keeper

// Per-block cost of the staking family with 21 validators: the Go modules'
// BeginBlock and EndBlock work against the x-staking, x-slashing and
// x-distribution contracts doing the same, on one chain. Reports time, gas,
// cgo crossings and store access per block.
//
// Build each contract from its lane's branch (Rust 1.86 and wasm-opt, as in
// bank_bench_test.go), then point these at the optimized files:
//
//	STAKING_BENCH_X_STAKING       x-staking with end_block (ud/rome-m8)
//	STAKING_BENCH_X_SLASHING      x-slashing (ud/rome-m10)
//	STAKING_BENCH_X_DISTRIBUTION  x-distribution (ud/rome-m11)
//
// x-distribution asks x-staking once per voter with validator_by_cons_addr,
// which m8's x-staking replaced with the batched validators_by_cons_addr.
// The host rewrites each single query into a batch of one, so the contract
// still makes its 21 queries into x-staking.
//
//	go test ./x/wasm/keeper -run TestStakingBench -v
//	go test ./x/wasm/keeper -run '^$' -bench BenchmarkStakingBlock -benchtime 500x

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution"
	distributiontypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	evidencekeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/keeper"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"

	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const benchValidators = 21

type benchValidator struct {
	operator sdk.ValAddress
	cons     sdk.ConsAddress
	power    int64
	pubkey   []byte // raw ed25519 key
}

// stakingBench is one chain with 21 bonded Go validators and the three
// contracts holding the same validators.
type stakingBench struct {
	ctx      sdk.Context
	keepers  TestKeepers
	n        *crossings
	slashing slashingkeeper.Keeper
	evidence *evidencekeeper.Keeper
	vals     []benchValidator
	funder   sdk.AccAddress

	xStaking, xSlashing, xDistribution sdk.AccAddress
	// roleFor answers a contract's x_contract query, by caller.
	roleFor map[string]map[string]string
	// effects counts the staking effects the host applied.
	effects int
	// batchHooks sends all hooks of one staking message to x-distribution in
	// one {"hooks":{"hooks":[...]}} call, before the bank effects
	// (STAKING_BENCH_BATCH_HOOKS=1; needs m11's batched x-distribution).
	batchHooks bool
	// distrRecords marks an x-distribution build after m11 bb84bc4a5: empty
	// instantiate, imported records, list-only hooks
	// (STAKING_BENCH_DISTR_RECORDS=1).
	distrRecords bool
}

// hostQuerier answers the system contract registry query.
type hostQuerier struct {
	WasmVMQueryHandler
	sb *stakingBench
}

func (q hostQuerier) HandleQuery(ctx sdk.Context, caller sdk.AccAddress, req wvm.QueryRequest) ([]byte, error) {
	if smart := req.Wasm; smart != nil && smart.Smart != nil && smart.Smart.ContractAddr == q.sb.xStaking.String() {
		var single struct {
			Q *struct {
				ConsAddr string `json:"cons_addr"`
			} `json:"validator_by_cons_addr"`
		}
		if json.Unmarshal(smart.Smart.Msg, &single) == nil && single.Q != nil {
			batch := *smart.Smart
			batch.Msg = []byte(fmt.Sprintf(`{"validators_by_cons_addr":{"cons_addrs":[%q]}}`, single.Q.ConsAddr))
			req.Wasm = &wvm.WasmQuery{Smart: &batch}
			resp, err := q.WasmVMQueryHandler.HandleQuery(ctx, caller, req)
			if err != nil {
				return nil, err
			}
			var list []json.RawMessage
			if err := json.Unmarshal(resp, &list); err != nil || len(list) != 1 {
				return nil, fmt.Errorf("validators_by_cons_addr answered %s", resp)
			}
			return list[0], nil
		}
	}
	if req.Custom == nil {
		return q.WasmVMQueryHandler.HandleQuery(ctx, caller, req)
	}
	var custom struct {
		XContract *struct{ Role string } `json:"x_contract"`
	}
	if err := json.Unmarshal(req.Custom, &custom); err != nil || custom.XContract == nil {
		return nil, fmt.Errorf("unsupported custom query %s", req.Custom)
	}
	addr, ok := q.sb.roleFor[caller.String()][custom.XContract.Role]
	if !ok {
		return []byte("null"), nil
	}
	return json.Marshal(addr)
}

// hostEffects applies x-staking's effects as a contract-staking host would:
// bank moves and burns on the pools, and hooks to slashing and distribution.
type hostEffects struct {
	Messenger
	sb *stakingBench
}

func (m hostEffects) DispatchMsg(ctx sdk.Context, contract sdk.AccAddress, port string, msg wvm.CosmosMsg) ([]sdk.Event, [][]byte, error) {
	var host struct {
		Staking []map[string]json.RawMessage `json:"staking"`
	}
	if msg.Custom == nil || json.Unmarshal(msg.Custom, &host) != nil || host.Staking == nil {
		return m.Messenger.DispatchMsg(ctx, contract, port, msg)
	}
	if m.sb.batchHooks {
		var hooks []json.RawMessage
		for _, effect := range host.Staking {
			if hook, ok := effect["hook"]; ok {
				hooks = append(hooks, hook)
			}
		}
		if len(hooks) > 0 {
			if err := m.sb.distributionHooks(ctx, hooks...); err != nil {
				return nil, nil, fmt.Errorf("distribution hooks: %w", err)
			}
		}
	}
	for _, effect := range host.Staking {
		m.sb.effects++
		if err := m.sb.applyEffect(ctx, effect); err != nil {
			return nil, nil, err
		}
	}
	return nil, nil, nil
}

var benchPools = map[string]string{
	"bonded_tokens_pool":     stakingtypes.BondedPoolName,
	"not_bonded_tokens_pool": stakingtypes.NotBondedPoolName,
}

func (sb *stakingBench) applyEffect(ctx sdk.Context, effect map[string]json.RawMessage) error {
	bk := sb.keepers.BankKeeper
	for kind, body := range effect {
		var e struct {
			Delegator string   `json:"delegator"`
			Pool      string   `json:"pool"`
			To        string   `json:"to"`
			Amount    sdk.Coin `json:"amount"`
		}
		if kind != "hook" && kind != "event" {
			if err := json.Unmarshal(body, &e); err != nil {
				return fmt.Errorf("effect %s: %w", kind, err)
			}
		}
		coins := sdk.Coins{e.Amount}
		switch kind {
		case "delegate_coins", "undelegate_coins":
			addr, err := sdk.AccAddressFromBech32(e.Delegator)
			if err != nil {
				return err
			}
			if kind == "delegate_coins" {
				return bk.DelegateCoinsFromAccountToModule(ctx, addr, benchPools[e.Pool], coins)
			}
			return bk.UndelegateCoinsFromModuleToAccount(ctx, stakingtypes.NotBondedPoolName, addr, coins)
		case "move_pool":
			from := stakingtypes.BondedPoolName
			if benchPools[e.To] == from {
				from = stakingtypes.NotBondedPoolName
			}
			return bk.SendCoinsFromModuleToModule(ctx, from, benchPools[e.To], coins)
		case "burn":
			return bk.BurnCoins(ctx, benchPools[e.Pool], coins)
		case "hook":
			var hook map[string]json.RawMessage
			if err := json.Unmarshal(body, &hook); err != nil {
				return err
			}
			msg := map[string]json.RawMessage{"hook": body}
			if _, bonded := hook["after_validator_bonded"]; bonded {
				if err := sb.sudo(ctx, sb.xSlashing, msg); err != nil {
					return fmt.Errorf("slashing hook: %w", err)
				}
			}
			if sb.batchHooks {
				return nil // sent with the message's other hooks
			}
			if err := sb.distributionHooks(ctx, body); err != nil {
				return fmt.Errorf("distribution hook %s: %w", body, err)
			}
			return nil
		case "event":
			return nil
		}
		return fmt.Errorf("unknown staking effect %s", kind)
	}
	return nil
}

// requireCranelift logs the libwasmvm in use and stops unless it is
// Cranelift, the compiler mainnet moves to.
func requireCranelift(tb testing.TB) {
	tb.Helper()
	info, err := wasmvm.LibwasmvmBuildInfo()
	require.NoError(tb, err)
	tb.Logf("libwasmvm %s compiler=%s %s", info.Version, info.Compiler, info.CompilerVersion)
	require.Equal(tb, "cranelift", info.Compiler, "time only Cranelift")
}

// stakingWasmVars name the contract builds; tests skip unless all are set.
var stakingWasmVars = []string{"STAKING_BENCH_X_STAKING", "STAKING_BENCH_X_SLASHING", "STAKING_BENCH_X_DISTRIBUTION"}

// skipWithoutStakingWasm skips before requireCranelift, so a plain go test
// with any libwasmvm skips instead of failing.
func skipWithoutStakingWasm(tb testing.TB) {
	tb.Helper()
	for _, name := range stakingWasmVars {
		if os.Getenv(name) == "" {
			tb.Skipf("%s not set; see the top of staking_bench_test.go", name)
		}
	}
}

func benchWasmEnv(tb testing.TB, name string) []byte {
	tb.Helper()
	path := os.Getenv(name)
	if path == "" {
		tb.Skipf("%s not set; see the top of staking_bench_test.go", name)
	}
	code, err := os.ReadFile(path)
	require.NoError(tb, err)
	return code
}

// distributionHooks sends hooks to x-distribution in one call. Builds after
// m11 bb84bc4a5 take only {"hooks":{"hooks":[...]}}, older ones one {"hook"}.
func (sb *stakingBench) distributionHooks(ctx sdk.Context, hooks ...json.RawMessage) error {
	if sb.distrRecords {
		return sb.sudo(ctx, sb.xDistribution, map[string]any{"hooks": map[string]any{"hooks": hooks}})
	}
	if len(hooks) != 1 {
		return fmt.Errorf("this x-distribution build takes one hook per call")
	}
	return sb.sudo(ctx, sb.xDistribution, map[string]json.RawMessage{"hook": hooks[0]})
}

// stakingSetup varies the starting state of one scenario.
type stakingSetup struct {
	slashParams func(*slashingtypes.Params)
	// beforeCopy runs on the Go modules before x-staking gets their records.
	beforeCopy func(tb testing.TB, sb *stakingBench)
}

func newStakingBench(tb testing.TB, setup stakingSetup) *stakingBench {
	tb.Helper()
	codes := map[string][]byte{}
	for _, name := range stakingWasmVars {
		codes[name] = benchWasmEnv(tb, name)
	}
	sb := &stakingBench{n: &crossings{}, batchHooks: os.Getenv("STAKING_BENCH_BATCH_HOOKS") == "1",
		distrRecords: os.Getenv("STAKING_BENCH_DISTR_RECORDS") == "1"}
	ctx, keepers := CreateTestInput(tb, false, AvailableCapabilities,
		WithWasmEngineDecorator(func(old types.WasmEngine) types.WasmEngine { return countingEngine{old, sb.n} }),
		WithQueryHandlerDecorator(func(old WasmVMQueryHandler) WasmVMQueryHandler { return hostQuerier{old, sb} }),
		WithMessageHandlerDecorator(func(old Messenger) Messenger { return hostEffects{old, sb} }),
	)
	ctx = ctx.WithBlockHeight(10).WithBlockTime(time.Unix(1_790_000_000, 0))
	sb.ctx, sb.keepers = ctx, keepers
	storeKeys := keepers.MultiStore.(*rootmulti.Store).StoreKeysByName()
	gov := authtypes.NewModuleAddress("gov").String()

	sb.slashing = slashingkeeper.NewKeeper(keepers.EncodingConfig.Codec, keepers.EncodingConfig.Amino,
		storeKeys[slashingtypes.StoreKey], keepers.StakingKeeper, gov)
	sb.evidence = evidencekeeper.NewKeeper(keepers.EncodingConfig.Codec, storeKeys[evidencetypes.StoreKey],
		keepers.StakingKeeper, sb.slashing)
	slashParams := slashingtypes.DefaultParams()
	if setup.slashParams != nil {
		setup.slashParams(&slashParams)
	}
	require.NoError(tb, sb.slashing.SetParams(ctx, slashParams))

	sk := keepers.StakingKeeper
	stakeParams := TestingStakeParams
	stakeParams.MaxValidators = 100
	require.NoError(tb, sk.SetParams(ctx, stakeParams))

	// 21 validators with different powers, bonded by one EndBlock.
	sb.funder = DeterministicAccountAddress(tb, 9)
	fundAccounts(tb, ctx, keepers.AccountKeeper, keepers.BankKeeper, sb.funder, sdk.NewCoins(sdk.NewInt64Coin("stake", 1e15)))
	msgs := stakingkeeper.NewMsgServerImpl(sk)
	for i := range benchValidators {
		key := ed25519.GenPrivKeyFromSecret([]byte{byte(i), 'v'})
		op := DeterministicAccountAddress(tb, byte(20+i))
		self := sdk.NewInt64Coin("stake", int64(i+1)*1_000_000_000)
		fundAccounts(tb, ctx, keepers.AccountKeeper, keepers.BankKeeper, op, sdk.NewCoins(self))
		commission := stakingtypes.NewCommissionRates(sdk.NewDecWithPrec(1, 1), sdk.NewDecWithPrec(2, 1), sdk.NewDecWithPrec(1, 2))
		msg, err := stakingtypes.NewMsgCreateValidator(sdk.ValAddress(op), key.PubKey(), self,
			stakingtypes.Description{Moniker: fmt.Sprintf("v%d", i)}, commission, sdk.OneInt())
		require.NoError(tb, err)
		_, err = msgs.CreateValidator(ctx, msg)
		require.NoError(tb, err)
		cons := sdk.ConsAddress(key.PubKey().Address())
		sb.vals = append(sb.vals, benchValidator{sdk.ValAddress(op), cons, sk.TokensToConsensusPower(ctx, self.Amount), key.PubKey().Bytes()})
		require.NoError(tb, sb.slashing.AddPubkey(ctx, key.PubKey()))
		sb.slashing.SetValidatorSigningInfo(ctx, cons,
			slashingtypes.NewValidatorSigningInfo(cons, ctx.BlockHeight(), 0, time.Unix(0, 0), false, 0))
	}
	require.Len(tb, staking.EndBlocker(ctx, sk), benchValidators)

	deployer := DeterministicAccountAddress(tb, 8)
	instantiate := func(code []byte, init any) sdk.AccAddress {
		codeID, _, err := keepers.ContractKeeper.Create(ctx, deployer, code, nil)
		require.NoError(tb, err)
		require.NoError(tb, keepers.ContractKeeper.PinCode(ctx, codeID))
		msg, err := json.Marshal(init)
		require.NoError(tb, err)
		addr, _, err := keepers.ContractKeeper.Instantiate(ctx, codeID, deployer, deployer, msg, "bench", nil)
		require.NoError(tb, err)
		return addr
	}

	// x-staking keeps the Go store's records, so a copy of them is its state.
	stakingInit := map[string]any{"params": map[string]any{
		"unbonding_time": fmt.Sprint(stakeParams.UnbondingTime.Nanoseconds()), "max_validators": stakeParams.MaxValidators,
		"max_entries": stakeParams.MaxEntries, "historical_entries": stakeParams.HistoricalEntries,
		"bond_denom": stakeParams.BondDenom, "min_commission_rate": stakeParams.MinCommissionRate.String(),
	}}
	copyStaking := func(contract sdk.AccAddress) {
		src := ctx.KVStore(storeKeys[stakingtypes.StoreKey])
		dst := prefix.NewStore(ctx.KVStore(keepers.WasmStoreKey), types.GetContractStorePrefix(contract))
		it := src.Iterator(nil, nil)
		defer it.Close()
		for ; it.Valid(); it.Next() {
			dst.Set(it.Key(), it.Value())
		}
	}
	if setup.beforeCopy != nil {
		setup.beforeCopy(tb, sb)
	}
	sb.xStaking = instantiate(codes["STAKING_BENCH_X_STAKING"], stakingInit)
	copyStaking(sb.xStaking)

	var infos []any
	for _, v := range sb.vals {
		infos = append(infos, map[string]any{
			"consensus_address": []byte(v.cons),
			"info": map[string]any{
				"start_height": fmt.Sprint(ctx.BlockHeight()), "index_offset": "0", "jailed_until_ns": "0",
				"tombstoned": false, "missed_blocks_counter": "0",
			},
			"missed_slots": []any{},
		})
	}
	sb.xSlashing = instantiate(codes["STAKING_BENCH_X_SLASHING"], map[string]any{
		"authority": gov,
		"params": map[string]any{
			"signed_blocks_window":       fmt.Sprint(slashParams.SignedBlocksWindow),
			"min_signed_per_window":      slashParams.MinSignedPerWindow.String(),
			"downtime_jail_duration_ns":  fmt.Sprint(slashParams.DowntimeJailDuration.Nanoseconds()),
			"slash_fraction_double_sign": slashParams.SlashFractionDoubleSign.String(),
			"slash_fraction_downtime":    slashParams.SlashFractionDowntime.String(),
		},
		"signing_infos": infos, "evidence": []any{},
	})

	distrParams := keepers.DistKeeper.GetParams(ctx)
	// Builds up to m11 bb84bc4a5 take these in the instantiate message; later
	// ones instantiate empty and get them as imported records.
	distrItems := map[string]any{
		"config": map[string]any{
			"authority": gov, "module_account": authtypes.NewModuleAddress(distributiontypes.ModuleName).String(),
			"base_denom": "stake",
		},
		"params": map[string]any{"community_tax": distrParams.CommunityTax.String(), "withdraw_addr_enabled": true},
		"pool":   []any{},
	}
	if sb.distrRecords {
		sb.xDistribution = instantiate(codes["STAKING_BENCH_X_DISTRIBUTION"], map[string]any{})
		store := prefix.NewStore(ctx.KVStore(keepers.WasmStoreKey), types.GetContractStorePrefix(sb.xDistribution))
		for name, value := range distrItems {
			bz, err := json.Marshal(value)
			require.NoError(tb, err)
			store.Set([]byte(name), bz)
		}
	} else {
		distrItems["community_pool"] = distrItems["pool"]
		delete(distrItems, "pool")
		sb.xDistribution = instantiate(codes["STAKING_BENCH_X_DISTRIBUTION"], distrItems)
	}
	sb.roleFor = map[string]map[string]string{
		sb.xSlashing.String():     {"x/staking": sb.xStaking.String()},
		sb.xDistribution.String(): {"x/staking": sb.xStaking.String()},
		sb.xStaking.String():      {"x/slashing": sb.xSlashing.String()},
	}
	// Distribution's records for each validator, as Go's hook made them.
	for _, v := range sb.vals {
		hook, err := json.Marshal(map[string]any{
			"after_validator_created": map[string]any{"validator": v.operator.String(), "consensus_pubkey": v.pubkey},
		})
		require.NoError(tb, err)
		require.NoError(tb, sb.distributionHooks(ctx, hook))
	}
	return sb
}

var benchBlockFees = sdk.NewCoins(sdk.NewInt64Coin("stake", 2_500_000))

func (sb *stakingBench) votes() []abci.VoteInfo {
	votes := make([]abci.VoteInfo, len(sb.vals))
	for i, v := range sb.vals {
		votes[i] = abci.VoteInfo{Validator: abci.Validator{Address: v.cons, Power: v.power}, BlockIdFlag: tmproto.BlockIDFlagCommit}
	}
	return votes
}

func (sb *stakingBench) beginBlockRequest() sdk.RequestBeginBlock {
	return sdk.RequestBeginBlock{LastCommitInfo: abci.CommitInfo{Votes: sb.votes()}}
}

func (sb *stakingBench) sudo(ctx sdk.Context, contract sdk.AccAddress, msg any) error {
	bz, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = sb.keepers.WasmKeeper.Sudo(ctx, contract, bz)
	return err
}

// fundFees puts one block's fees in the fee collector, as the ante handler
// would. Both sides pay it.
func (sb *stakingBench) fundFees(ctx sdk.Context) error {
	return sb.keepers.BankKeeper.SendCoinsFromAccountToModule(ctx, sb.funder, authtypes.FeeCollectorName, benchBlockFees)
}

type blockWork struct {
	name             string
	native, contract func(sb *stakingBench, ctx sdk.Context) error
}

func stakingBlockWork() []blockWork {
	return []blockWork{
		{
			// Bonded set and queues at the end of a block with no changes.
			name: "staking_end_block",
			native: func(sb *stakingBench, ctx sdk.Context) error {
				if n := len(staking.EndBlocker(ctx, sb.keepers.StakingKeeper)); n != 0 {
					return fmt.Errorf("%d validator updates", n)
				}
				return nil
			},
			contract: func(sb *stakingBench, ctx sdk.Context) error {
				return sb.sudo(ctx, sb.xStaking, map[string]any{"end_block": map[string]any{}})
			},
		},
		{
			// Signing window update for 21 votes, all signed.
			name: "slashing_begin_block",
			native: func(sb *stakingBench, ctx sdk.Context) error {
				slashing.BeginBlocker(ctx, sb.beginBlockRequest(), sb.slashing)
				return nil
			},
			contract: func(sb *stakingBench, ctx sdk.Context) error {
				votes := make([]any, len(sb.vals))
				for i, v := range sb.vals {
					votes[i] = map[string]any{"address": []byte(v.cons), "power": fmt.Sprint(v.power), "signed": true}
				}
				return sb.sudo(ctx, sb.xSlashing, map[string]any{"begin_block": map[string]any{
					"votes": votes, "evidence": []any{}, "evidence_max_age": nil,
				}})
			},
		},
		{
			// Fee allocation to 21 voters. The contract host first moves the
			// fee collector's coins to the distribution account.
			name: "distribution_begin_block",
			native: func(sb *stakingBench, ctx sdk.Context) error {
				if err := sb.fundFees(ctx); err != nil {
					return err
				}
				distribution.BeginBlocker(ctx, sb.beginBlockRequest(), sb.keepers.DistKeeper)
				return nil
			},
			contract: func(sb *stakingBench, ctx sdk.Context) error {
				if err := sb.fundFees(ctx); err != nil {
					return err
				}
				bk := sb.keepers.BankKeeper
				fees := bk.GetAllBalances(ctx, authtypes.NewModuleAddress(authtypes.FeeCollectorName))
				if err := bk.SendCoinsFromModuleToModule(ctx, authtypes.FeeCollectorName, distributiontypes.ModuleName, fees); err != nil {
					return err
				}
				votes := make([]any, len(sb.vals))
				for i, v := range sb.vals {
					votes[i] = map[string]any{"validator": v.cons.String(), "power": v.power}
				}
				return sb.sudo(ctx, sb.xDistribution, map[string]any{"begin_block": map[string]any{
					"fees": fees, "votes": votes,
				}})
			},
		},
		{
			// What distribution's lookups cost alone: one x-staking query per
			// voter, as m11 does now.
			name: "x_staking_lookup_single",
			contract: func(sb *stakingBench, ctx sdk.Context) error {
				for _, v := range sb.vals {
					msg := fmt.Sprintf(`{"validators_by_cons_addr":{"cons_addrs":[%q]}}`, v.cons.String())
					if _, err := sb.keepers.WasmKeeper.QuerySmart(ctx, sb.xStaking, []byte(msg)); err != nil {
						return err
					}
				}
				return nil
			},
		},
		{
			// The same lookups as one batched query.
			name: "x_staking_lookup_batch",
			contract: func(sb *stakingBench, ctx sdk.Context) error {
				addrs := make([]string, len(sb.vals))
				for i, v := range sb.vals {
					addrs[i] = v.cons.String()
				}
				msg, err := json.Marshal(map[string]any{"validators_by_cons_addr": map[string]any{"cons_addrs": addrs}})
				if err != nil {
					return err
				}
				_, err = sb.keepers.WasmKeeper.QuerySmart(ctx, sb.xStaking, msg)
				return err
			},
		},
	}
}

type blockSide struct {
	name string
	op   func(*stakingBench, sdk.Context) error
}

// sides lists the Go side, when there is one, then the contract side.
func (w blockWork) sides() []blockSide {
	if w.native == nil {
		return []blockSide{{"contract", w.contract}}
	}
	return []blockSide{{"go", w.native}, {"contract", w.contract}}
}

// runBlock runs op as the next block: a new height, a cached context written
// on success.
func (sb *stakingBench) runBlock(op func(*stakingBench, sdk.Context) error) (uint64, error) {
	sb.ctx = sb.ctx.WithBlockHeight(sb.ctx.BlockHeight() + 1).WithBlockTime(sb.ctx.BlockTime().Add(2 * time.Second))
	gm := storetypes.NewInfiniteGasMeter()
	ctx, write := sb.ctx.WithGasMeter(gm).CacheContext()
	if err := op(sb, ctx); err != nil {
		return 0, err
	}
	write()
	return gm.GasConsumed(), nil
}

func (sb *stakingBench) measure(op func(*stakingBench, sdk.Context) error) (opCost, error) {
	var ops storeOps
	sb.keepers.MultiStore.SetTracer(&ops)
	defer sb.keepers.MultiStore.SetTracer(nil)
	*sb.n = crossings{}
	gas, err := sb.runBlock(op)
	return opCost{Gas: gas, Cross: *sb.n, Store: ops}, err
}

// TestStakingBench runs four blocks in which the Go modules and the
// contracts each do every piece of block work, checks that both sides agree
// on what they track, then logs the cost of one more block per side.
func TestStakingBench(t *testing.T) {
	sb := newStakingBench(t, stakingSetup{})
	work := stakingBlockWork()
	for range 4 {
		_, err := sb.runBlock(func(sb *stakingBench, ctx sdk.Context) error {
			for _, w := range work {
				if w.native == nil {
					continue // lookups only; nothing to compare
				}
				if err := w.native(sb, ctx); err != nil {
					return fmt.Errorf("%s go: %w", w.name, err)
				}
				if err := w.contract(sb, ctx); err != nil {
					return fmt.Errorf("%s contract: %w", w.name, err)
				}
			}
			return nil
		})
		require.NoError(t, err)
	}
	require.Zero(t, sb.effects, "steady-state blocks emitted staking effects")

	for _, v := range sb.vals[:3] {
		info, found := sb.slashing.GetValidatorSigningInfo(sb.ctx, v.cons)
		require.True(t, found)
		resp, err := sb.keepers.WasmKeeper.QuerySmart(sb.ctx, sb.xSlashing,
			[]byte(fmt.Sprintf(`{"signing_info":{"address":%q}}`, v.cons.String())))
		require.NoError(t, err)
		var got struct {
			Info struct {
				IndexOffset string `json:"index_offset"`
				Missed      string `json:"missed_blocks_counter"`
			}
		}
		require.NoError(t, json.Unmarshal(resp, &got), string(resp))
		require.Equal(t, fmt.Sprint(info.IndexOffset), got.Info.IndexOffset)
		require.Equal(t, fmt.Sprint(info.MissedBlocksCounter), got.Info.Missed)
	}
	for _, v := range sb.vals[:3] {
		want := sb.keepers.DistKeeper.GetValidatorOutstandingRewards(sb.ctx, v.operator).Rewards
		resp, err := sb.keepers.WasmKeeper.QuerySmart(sb.ctx, sb.xDistribution,
			[]byte(fmt.Sprintf(`{"validator_rewards":{"validator":%q}}`, v.operator.String())))
		require.NoError(t, err)
		var got struct {
			Outstanding json.RawMessage `json:"outstanding"`
		}
		require.NoError(t, json.Unmarshal(resp, &got), string(resp))
		t.Logf("validator %s outstanding go=%s contract=%s", v.operator, want, got.Outstanding)
		require.Contains(t, string(got.Outstanding), want.AmountOf("stake").String())
	}

	for _, w := range work {
		for _, side := range w.sides() {
			c, err := sb.measure(side.op)
			require.NoError(t, err, "%s %s", w.name, side.name)
			t.Logf("%-24s %-8s gas=%-7d vm=%-2d cb=%-3d %+v store=%+v",
				w.name, side.name, c.Gas, c.Cross.VMCalls, c.Cross.callbacks(), c.Cross, c.Store)
		}
	}
}

// BenchmarkStakingBlock times one block's staking-family work through the Go
// modules and the contracts with pinned code and warm caches.
func BenchmarkStakingBlock(bm *testing.B) {
	skipWithoutStakingWasm(bm)
	requireCranelift(bm)
	sb := newStakingBench(bm, stakingSetup{})
	for _, w := range stakingBlockWork() {
		for _, side := range w.sides() {
			bm.Run(w.name+"/"+side.name, func(bm *testing.B) {
				for range 3 {
					_, err := sb.runBlock(side.op)
					require.NoError(bm, err)
				}
				c, err := sb.measure(side.op)
				require.NoError(bm, err)
				bm.ResetTimer()
				for range bm.N {
					if _, err := sb.runBlock(side.op); err != nil {
						bm.Fatal(err)
					}
				}
				bm.StopTimer()
				bm.ReportMetric(float64(c.Gas), "gas/op")
				bm.ReportMetric(float64(c.Cross.VMCalls), "vmcalls/op")
				bm.ReportMetric(float64(c.Cross.callbacks()), "callbacks/op")
				bm.ReportMetric(float64(c.Store.Reads), "reads/op")
				bm.ReportMetric(float64(c.Store.Writes+c.Store.Deletes), "writes/op")
			})
		}
	}
}
