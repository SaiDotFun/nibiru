package xcontracttest_test

import (
	"bytes"
	"math/rand"
	"testing"
	"time"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/app/xcontracttest"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	mintkeeper "github.com/NibiruChain/nibiru/v2/x/mint/keeper"
	"github.com/NibiruChain/nibiru/v2/x/mint/mintmod"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

var stranger = authtypes.NewModuleAddress("xcontracttest-stranger").String()

// mintModule compares x/mint with the x-mint contract.
func mintModule() xcontracttest.Module {
	return xcontracttest.Module{
		Name:     "x/mint",
		Setup:    seedMint,
		Activate: func(chain *app.NibiruApp, ctx sdk.Context) error { return chain.InflationKeeper.ActivateContract(ctx) },
		Project:  projectMint,
		Draw:     drawMintStep,
		Simplify: simplifyMintStep,
	}
}

// seedMint leaves a residue in the mint account, which the next payout sweeps
// to the strategic reserve.
func seedMint(chain *app.NibiruApp, ctx sdk.Context) error {
	return chain.BankKeeper.MintCoins(ctx, mint.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 7)))
}

// projectMint is the exported genesis plus every query response.
func projectMint(chain *app.NibiruApp, ctx sdk.Context) any {
	query := mintkeeper.NewQuerier(chain.InflationKeeper)
	goCtx := sdk.WrapSDKContext(ctx)
	result := func(v any, err error) any {
		if err != nil {
			return "error"
		}
		return v
	}
	return map[string]any{
		"genesis":   mintmod.ExportGenesis(ctx, chain.InflationKeeper),
		"params":    result(query.Params(goCtx, &mint.QueryParamsRequest{})),
		"period":    result(query.Period(goCtx, &mint.QueryPeriodRequest{})),
		"skipped":   result(query.SkippedEpochs(goCtx, &mint.QuerySkippedEpochsRequest{})),
		"provision": result(query.EpochMintProvision(goCtx, &mint.QueryEpochMintProvisionRequest{})),
		"rate":      result(query.InflationRate(goCtx, &mint.QueryInflationRateRequest{})),
		"supply":    result(query.CirculatingSupply(goCtx, &mint.QueryCirculatingSupplyRequest{})),
	}
}

var (
	advances  = []time.Duration{5 * time.Second, time.Hour, 23 * time.Hour, 24 * time.Hour, 25 * time.Hour, 72 * time.Hour}
	factorSet = []string{"0", "1", "-1", "0.0001", "-0.000001", "2.5", "123.456", "0.000000000000000001", "-17827464.9"}
	shares    = [][3]string{
		{"0.354825", "0.281250", "0.363925"},
		{"1", "0", "0"},
		{"0", "1", "0"},
		{"0", "0", "1"},
		{"0.333333333333333333", "0.333333333333333333", "0.333333333333333334"},
		{"1.5", "-0.5", "0"},
		{"0.5", "0.5", "0.5"},
	}
	counts = []uint64{0, 1, 2, 3, 30, 365}
)

func drawMintStep(r *rand.Rand) xcontracttest.Step {
	sender := testutil.ADDR_SUDO_ROOT
	if r.Intn(8) == 0 {
		sender = stranger
	}
	switch n := r.Intn(20); {
	case n < 9:
		return xcontracttest.Step{Advance: advances[r.Intn(len(advances))]}
	case n < 13:
		return xcontracttest.Step{Msg: &mint.MsgToggleInflation{Sender: sender, Enable: r.Intn(4) != 0}}
	default:
		msg := &mint.MsgEditInflationParams{Sender: sender}
		if r.Intn(2) == 0 {
			size := 6
			if r.Intn(10) == 0 {
				size = 5
			}
			for range size {
				msg.PolynomialFactors = append(msg.PolynomialFactors, sdkmath.LegacyMustNewDecFromStr(factorSet[r.Intn(len(factorSet))]))
			}
		}
		if r.Intn(3) == 0 {
			s := shares[r.Intn(len(shares))]
			msg.InflationDistribution = &mint.InflationDistribution{
				CommunityPool:     sdkmath.LegacyMustNewDecFromStr(s[0]),
				StakingRewards:    sdkmath.LegacyMustNewDecFromStr(s[1]),
				StrategicReserves: sdkmath.LegacyMustNewDecFromStr(s[2]),
			}
		}
		count := func() *sdkmath.Int {
			if r.Intn(3) != 0 {
				return nil
			}
			v := sdkmath.NewIntFromUint64(counts[r.Intn(len(counts))])
			return &v
		}
		msg.EpochsPerPeriod, msg.PeriodsPerYear, msg.MaxPeriod = count(), count(), count()
		return xcontracttest.Step{Msg: msg}
	}
}

// simplifyMintStep shortens block gaps, uses the root sender and drops one
// parameter field at a time.
func simplifyMintStep(step xcontracttest.Step) []xcontracttest.Step {
	var out []xcontracttest.Step
	switch msg := step.Msg.(type) {
	case nil:
		for _, d := range advances {
			if d < step.Advance {
				out = append(out, xcontracttest.Step{Advance: d})
			}
		}
	case *mint.MsgToggleInflation:
		if msg.Sender != testutil.ADDR_SUDO_ROOT {
			out = append(out, xcontracttest.Step{Msg: &mint.MsgToggleInflation{Sender: testutil.ADDR_SUDO_ROOT, Enable: msg.Enable}})
		}
	case *mint.MsgEditInflationParams:
		edit := func(change func(*mint.MsgEditInflationParams)) {
			c := *msg
			change(&c)
			out = append(out, xcontracttest.Step{Msg: &c})
		}
		if msg.Sender != testutil.ADDR_SUDO_ROOT {
			edit(func(c *mint.MsgEditInflationParams) { c.Sender = testutil.ADDR_SUDO_ROOT })
		}
		if msg.PolynomialFactors != nil {
			edit(func(c *mint.MsgEditInflationParams) { c.PolynomialFactors = nil })
		}
		if msg.InflationDistribution != nil {
			edit(func(c *mint.MsgEditInflationParams) { c.InflationDistribution = nil })
		}
		if msg.EpochsPerPeriod != nil {
			edit(func(c *mint.MsgEditInflationParams) { c.EpochsPerPeriod = nil })
		}
		if msg.PeriodsPerYear != nil {
			edit(func(c *mint.MsgEditInflationParams) { c.PeriodsPerYear = nil })
		}
		if msg.MaxPeriod != nil {
			edit(func(c *mint.MsgEditInflationParams) { c.MaxPeriod = nil })
		}
	}
	return out
}

func TestMintParity(t *testing.T) {
	xcontracttest.Check(t, mintModule(), xcontracttest.Config{Seed: 1, Runs: 4, Steps: 40})
}

// wrongMintWasm is the embedded x-mint with its "day" epoch identifier
// renamed, so the contract ignores every daily epoch.
func wrongMintWasm(t *testing.T) []byte {
	code := mint.ContractWasm()
	from, to := []byte("factorsdayinflation_account"), []byte("factorsdaxinflation_account")
	require.Equal(t, 1, bytes.Count(code, from), "x-mint artifact changed; pick a new mutation")
	return bytes.Replace(code, from, to, 1)
}

func TestMintParityCatchesWrongContract(t *testing.T) {
	wrong := wrongMintWasm(t)
	module := mintModule()
	module.Activate = func(chain *app.NibiruApp, ctx sdk.Context) error {
		if err := chain.InflationKeeper.ActivateContract(ctx); err != nil {
			return err
		}
		addr, _ := chain.InflationKeeper.ContractAddr(ctx)
		codeID, _, err := wasmkeeper.NewGovPermissionKeeper(&chain.WasmKeeper).Create(
			ctx, mintkeeper.ContractSender(), wrong, &wasmtypes.AccessConfig{Permission: wasmtypes.AccessTypeNobody})
		if err != nil {
			return err
		}
		// Point the registered instance at the wrong code; its storage layout
		// is unchanged.
		info := chain.WasmKeeper.GetContractInfo(ctx, addr)
		info.CodeID = codeID
		ctx.KVStore(chain.GetKey(wasmtypes.StoreKey)).Set(wasmtypes.GetContractAddressKey(addr), chain.AppCodec().MustMarshal(info))
		return nil
	}
	mismatch := xcontracttest.Run(t, module, xcontracttest.Config{Seed: 1, Runs: 4, Steps: 40})
	require.NotNil(t, mismatch, "the harness missed a contract that skips daily epochs")
	t.Log(mismatch)
	require.Contains(t, []string{"state", "events", "balances"}, mismatch.Field)
	// The shortest failing sequence is a single day boundary.
	require.Len(t, mismatch.Steps, 1, mismatch.Error())
	require.Nil(t, mismatch.Steps[0].Msg)
}
