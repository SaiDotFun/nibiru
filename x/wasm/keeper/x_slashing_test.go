package keeper_test

import (
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence"
	evidencekeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/keeper"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	nativeslashing "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/slashing"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// slashingWorld is one chain state with staking, slashing and evidence keepers
// wired as the app wires them.
type slashingWorld struct {
	ctx      sdk.Context
	k        keeper.TestKeepers
	keys     map[string]storetypes.StoreKey
	staking  *stakingkeeper.Keeper
	slashing slashingkeeper.Keeper
	evidence evidencekeeper.Keeper
}

// lateHost and lateQueries add the system contract host once the keepers that
// it needs exist.
type lateHost struct {
	next  keeper.Messenger
	world *slashingWorld
}

func (h lateHost) DispatchMsg(ctx sdk.Context, contract sdk.AccAddress, port string, msg wvm.CosmosMsg) ([]sdk.Event, [][]byte, error) {
	w := h.world
	return keeper.NewXHost(h.next, w.k.WasmKeeper, w.k.BankKeeper, w.k.AccountKeeper, map[string]keeper.XRoleHandler{
		stakingkeeper.ContractRole: w.staking.HandleContractMessage,
	}).DispatchMsg(ctx, contract, port, msg)
}

type lateQueries struct {
	next  keeper.WasmVMQueryHandler
	world *slashingWorld
}

func (q lateQueries) HandleQuery(ctx sdk.Context, caller sdk.AccAddress, request wvm.QueryRequest) ([]byte, error) {
	return keeper.NewXQueryRouter(q.world.k.WasmKeeper, nil)(q.next).HandleQuery(ctx, caller, request)
}

func newSlashingWorld(t *testing.T) *slashingWorld {
	w := &slashingWorld{}
	w.ctx, w.k = keeper.CreateTestInput(t, false, keeper.AvailableCapabilities,
		keeper.WithMessageHandlerDecorator(func(old keeper.Messenger) keeper.Messenger { return lateHost{old, w} }),
		keeper.WithQueryHandlerDecorator(func(old keeper.WasmVMQueryHandler) keeper.WasmVMQueryHandler { return lateQueries{old, w} }),
	)
	w.keys = w.k.MultiStore.(interface {
		StoreKeysByName() map[string]storetypes.StoreKey
	}).StoreKeysByName()
	authority := authtypes.NewModuleAddress("gov").String()
	cdc := w.k.EncodingConfig.Codec
	w.staking = stakingkeeper.NewKeeper(cdc, w.keys[stakingtypes.StoreKey], w.k.AccountKeeper, w.k.BankKeeper, authority)
	w.slashing = slashingkeeper.NewKeeper(cdc, w.k.EncodingConfig.Amino, w.keys[slashingtypes.StoreKey], w.staking, authority)
	w.staking.SetHooks(w.slashing.Hooks())
	w.evidence = *evidencekeeper.NewKeeper(cdc, w.keys[evidencetypes.StoreKey], w.staking, w.slashing)
	contract := slashing.BindWasm(w.k.WasmKeeper, w.slashing, w.evidence)
	w.staking.BindContract(w.k.WasmKeeper, w.k.WasmStoreKey, contract.StakingHooks)
	return w
}

func (w *slashingWorld) activation(code []byte) xcontract.Contract[xcontract.None] {
	return slashing.Activation(w.k.WasmKeeper, w.slashing, w.evidence, w.keys[slashingtypes.StoreKey], code)
}

func (w *slashingWorld) activate(t *testing.T, stakingCode, slashingCode []byte) {
	p := w.staking.GetParams(w.ctx)
	key := w.keys[stakingtypes.StoreKey]
	require.NoError(t, xcontract.ActivateAll(w.ctx, xcontract.Contract[xcontract.None]{
		Wasm: w.k.WasmKeeper, Role: stakingkeeper.ContractRole, Label: "x-staking",
		Creator: authtypes.NewModuleAddress("x-staking"), Code: stakingCode, Store: key,
		Instantiate: func(sdk.Context) (map[string]any, error) {
			return map[string]any{"params": map[string]any{
				"unbonding_time": fmt.Sprint(int64(p.UnbondingTime)), "max_validators": p.MaxValidators,
				"max_entries": p.MaxEntries, "historical_entries": p.HistoricalEntries,
				"bond_denom": p.BondDenom, "min_commission_rate": p.MinCommissionRate.String(),
			}}, nil
		},
		Records: mapping.StakingRecords(key),
	}, w.activation(slashingCode)))
}

// slashingBlock is everything that must be the same on both chains.
type slashingBlock struct {
	Events     []sdk.Event
	Updates    []abci.ValidatorUpdate
	Results    []string
	Validators []stakingtypes.Validator
	Slashing   *slashingtypes.GenesisState
	Infos      *slashingtypes.QuerySigningInfosResponse
	Evidence   *evidencetypes.QueryAllEvidenceResponse
	Exported   *evidencetypes.GenesisState
	Balances   []sdk.Coins
}

func (w *slashingWorld) block(
	t *testing.T, req sdk.RequestBeginBlock, msgs []sdk.Msg, accounts []sdk.AccAddress,
) (b slashingBlock) {
	ctx := w.ctx.WithEventManager(sdk.NewEventManager())
	nativeslashing.BeginBlocker(ctx, req, w.slashing)
	evidence.BeginBlocker(ctx, req, w.evidence)
	slashingServer := slashingkeeper.NewMsgServerImpl(w.slashing)
	stakingServer := stakingkeeper.NewMsgServerImpl(w.staking)
	for _, msg := range msgs {
		cache, commit := ctx.CacheContext()
		var err error
		switch msg := msg.(type) {
		case *slashingtypes.MsgUnjail:
			_, err = slashingServer.Unjail(cache, msg)
		case *slashingtypes.MsgUpdateParams:
			_, err = slashingServer.UpdateParams(cache, msg)
		case *stakingtypes.MsgCreateValidator:
			_, err = stakingServer.CreateValidator(cache, msg)
		case *stakingtypes.MsgDelegate:
			_, err = stakingServer.Delegate(cache, msg)
		case *stakingtypes.MsgUndelegate:
			_, err = stakingServer.Undelegate(cache, msg)
		case *stakingtypes.MsgBeginRedelegate:
			_, err = stakingServer.BeginRedelegate(cache, msg)
		}
		if err == nil {
			commit()
		}
		codespace, code, _ := sdkioerrors.ABCIInfo(err, false)
		b.Results = append(b.Results, fmt.Sprintf("%T %s/%d", msg, codespace, code))
	}
	b.Updates = w.staking.BlockValidatorUpdates(ctx)
	b.Events = ctx.EventManager().Events()
	for _, event := range b.Events {
		// The Wasm module sorts the attributes of a slash's bank events when it
		// hands them to the contract's reply.
		if event.Type != slashingtypes.EventTypeSlash && event.Type != slashingtypes.EventTypeLiveness {
			slices.SortStableFunc(event.Attributes, func(a, b abci.EventAttribute) int {
				return strings.Compare(a.Key, b.Key)
			})
		}
	}

	b.Validators = w.staking.GetAllValidators(ctx)
	b.Slashing = w.slashing.ExportGenesis(ctx)
	// Go also keeps the slots that hold no miss.
	for i, validator := range b.Slashing.MissedBlocks {
		missed := []slashingtypes.MissedBlock{}
		for _, slot := range validator.MissedBlocks {
			if slot.Missed {
				missed = append(missed, slot)
			}
		}
		b.Slashing.MissedBlocks[i].MissedBlocks = missed
	}
	var err error
	b.Infos, err = w.slashing.SigningInfos(ctx, &slashingtypes.QuerySigningInfosRequest{})
	require.NoError(t, err)
	b.Evidence, err = w.evidence.AllEvidence(ctx, &evidencetypes.QueryAllEvidenceRequest{})
	require.NoError(t, err)
	b.Exported = evidence.ExportGenesis(ctx, w.evidence)
	for _, item := range b.Exported.Evidence {
		hash := item.GetCachedValue().(*evidencetypes.Equivocation).Hash()
		_, err := w.evidence.Evidence(ctx, &evidencetypes.QueryEvidenceRequest{Hash: hash.String()})
		require.NoError(t, err)
	}
	for _, account := range accounts {
		b.Balances = append(b.Balances, w.k.BankKeeper.GetAllBalances(ctx, account))
	}
	return b
}

// TestSlashingContractMatchesModule runs the same random blocks on two chains
// and moves one of them to the x-staking and x-slashing contracts on the way.
// Build each contract on its own as TestStakingContractMatchesModule says,
// then set X_STAKING_WASM and X_SLASHING_WASM.
func TestSlashingContractMatchesModule(t *testing.T) {
	var codes [2][]byte
	for i, name := range []string{"X_STAKING_WASM", "X_SLASHING_WASM"} {
		path := os.Getenv(name)
		if path == "" {
			t.Skip(name + " is not set")
		}
		var err error
		codes[i], err = os.ReadFile(path)
		require.NoError(t, err)
	}
	for seed := int64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { compareSlashing(t, codes[0], codes[1], seed) })
	}
}

func compareSlashing(t *testing.T, stakingCode, slashingCode []byte, seed int64) {
	r := rand.New(rand.NewSource(seed))
	native, moved := newSlashingWorld(t), newSlashingWorld(t)
	worlds := []*slashingWorld{native, moved}

	accounts := make([]sdk.AccAddress, 6)
	pubkeys := make([]*ed25519.PubKey, len(accounts))
	for i := range accounts {
		accounts[i] = make([]byte, 20)
		r.Read(accounts[i])
		pubkeys[i] = ed25519.GenPrivKeyFromSecret(accounts[i]).PubKey().(*ed25519.PubKey)
	}
	authority := native.slashing.GetAuthority()
	// Penalties are large and windows short, so every path runs often.
	params := slashingtypes.NewParams(12, sdkmath.LegacyNewDecWithPrec(5, 1), 15*time.Second,
		sdkmath.LegacyNewDecWithPrec(5, 2), sdkmath.LegacyNewDecWithPrec(1, 2))
	for _, w := range worlds {
		p := w.staking.GetParams(w.ctx)
		p.UnbondingTime, p.MaxValidators = 40*time.Second, 5
		require.NoError(t, w.staking.SetParams(w.ctx, p))
		require.NoError(t, w.slashing.SetParams(w.ctx, params))
		w.ctx = w.ctx.WithConsensusParams(&tmproto.ConsensusParams{Evidence: &tmproto.EvidenceParams{
			MaxAgeNumBlocks: 20, MaxAgeDuration: 40 * time.Second,
		}})
		for _, account := range accounts {
			w.k.Faucet.Fund(w.ctx, account, sdk.NewInt64Coin("stake", 90_000_000))
		}
	}

	const blocks, switchAt = 300, 100
	seen := map[string]int{}
	now := native.ctx.BlockTime()
	offline := -1
	for height := range blocks {
		at := fmt.Sprintf("block %d", height)
		if height == switchAt {
			require.NotEmpty(t, native.evidence.GetAllEvidence(native.ctx), "no evidence to import")
			moved.activate(t, stakingCode, slashingCode)
			iter := moved.ctx.KVStore(moved.keys[slashingtypes.StoreKey]).Iterator(nil, nil)
			require.False(t, iter.Valid(), "native records are left")
			iter.Close()
		}
		now = now.Add(time.Duration(r.Int63n(int64(4 * time.Second))))
		if height%25 == 0 {
			offline = r.Intn(len(accounts))
		}
		req := sdk.RequestBeginBlock{}
		for i := range accounts {
			validator, found := native.staking.GetValidator(native.ctx, sdk.ValAddress(accounts[i]))
			if !found || !validator.IsBonded() {
				continue
			}
			signer := abci.Validator{Address: pubkeys[i].Address(), Power: validator.ConsensusPower(sdk.DefaultPowerReduction)}
			flag := tmproto.BlockIDFlagCommit
			if (i == offline && r.Intn(5) > 0) || r.Intn(20) == 0 {
				flag = tmproto.BlockIDFlagAbsent
			}
			req.LastCommitInfo.Votes = append(req.LastCommitInfo.Votes, abci.VoteInfo{Validator: signer, BlockIdFlag: flag})
			// One double sign on each side of the switch.
			if i == 1 && height == switchAt/2 || i == 2 && height >= switchAt+60 && height < switchAt+90 {
				req.ByzantineValidators = append(req.ByzantineValidators, abci.Misbehavior{
					Type: abci.MisbehaviorType_DUPLICATE_VOTE, Validator: signer,
					Height: native.ctx.BlockHeight() - 1, Time: now.Add(-3 * time.Second),
				})
			}
		}

		var msgs []sdk.Msg
		if height == 0 {
			for i, account := range accounts {
				msg, err := stakingtypes.NewMsgCreateValidator(sdk.ValAddress(account), pubkeys[i],
					sdk.NewInt64Coin("stake", 20_000_000+r.Int63n(9_000_000)), stakingtypes.NewDescription("v", "", "", "", ""),
					stakingtypes.NewCommissionRates(sdk.ZeroDec(), sdk.OneDec(), sdk.OneDec()), sdkmath.OneInt())
				require.NoError(t, err)
				msgs = append(msgs, msg)
			}
		} else {
			pick := func() sdk.AccAddress { return accounts[r.Intn(len(accounts))] }
			coin := sdk.NewInt64Coin("stake", 1+r.Int63n(3_000_000))
			switch r.Intn(6) {
			case 0:
				msgs = append(msgs, stakingtypes.NewMsgDelegate(pick(), sdk.ValAddress(pick()), coin))
			case 1:
				msgs = append(msgs, stakingtypes.NewMsgUndelegate(pick(), sdk.ValAddress(pick()), coin))
			case 2:
				from, to := pick(), pick()
				msgs = append(msgs, stakingtypes.NewMsgBeginRedelegate(pick(), sdk.ValAddress(from), sdk.ValAddress(to), coin))
			default:
				msgs = append(msgs, slashingtypes.NewMsgUnjail(sdk.ValAddress(pick())))
			}
			if r.Intn(30) == 0 {
				params.SlashFractionDowntime = sdk.NewDecWithPrec(1+r.Int63n(30), 3)
				msgs = append(msgs, &slashingtypes.MsgUpdateParams{Authority: authority, Params: params},
					&slashingtypes.MsgUpdateParams{Authority: pick().String(), Params: params})
			}
		}

		var results [2]slashingBlock
		for i, w := range worlds {
			w.ctx = w.ctx.WithBlockHeight(w.ctx.BlockHeight() + 1).WithBlockTime(now)
			results[i] = w.block(t, req, msgs, accounts)
		}
		require.Equal(t, results[0].Results, results[1].Results, at)
		require.Equal(t, results[0].Events, results[1].Events, at)
		require.Equal(t, results[0], results[1], at)
		for _, result := range results[0].Results {
			seen[result]++
		}
		for _, event := range results[0].Events {
			if reason, ok := event.GetAttribute(slashingtypes.AttributeKeyReason); ok {
				seen["slash "+reason.Value]++
			}
		}
	}
	t.Log(seen)
	require.NotZero(t, seen["slash "+slashingtypes.AttributeValueMissingSignature])
	require.Equal(t, 2, seen["slash "+slashingtypes.AttributeValueDoubleSign])
	require.NotZero(t, seen["*types.MsgUnjail /0"])

	// Malformed queries must be answered natively, not sent round in circles.
	_, err := moved.slashing.Params(moved.ctx, nil)
	require.ErrorContains(t, err, "empty request")
	_, err = moved.slashing.SigningInfo(moved.ctx, &slashingtypes.QuerySigningInfoRequest{})
	require.ErrorContains(t, err, "invalid request")
	_, err = moved.evidence.Evidence(moved.ctx, &evidencetypes.QueryEvidenceRequest{})
	require.ErrorContains(t, err, "hash is empty")

	// A restart from an export writes the native records again next to the
	// registered contract. Restoring the binding must accept and delete them.
	want := moved.slashing.ExportGenesis(moved.ctx)
	moved.slashing.InitGenesis(moved.ctx, moved.staking, want)
	require.NoError(t, moved.activation(slashingCode).Init(moved.ctx, false))
	iter := moved.ctx.KVStore(moved.keys[slashingtypes.StoreKey]).Iterator(nil, nil)
	defer iter.Close()
	require.False(t, iter.Valid())
	require.Equal(t, want, moved.slashing.ExportGenesis(moved.ctx))
}
