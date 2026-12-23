package xcontracttest_test

import (
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/app/xcontracttest"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	tftypes "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
)

// tfArtifact is the optimized x-tokenfactory contract, which is not embedded
// yet. Build: just rs optimizer build --manifest-path Cargo.toml
// -p x-tokenfactory --output-dir wasm-contracts/artifacts
const tfArtifact = "../../wasm-contracts/artifacts/x_tokenfactory.wasm"

var (
	tfPool = []string{
		testutil.ADDR_SUDO_ROOT,
		authtypes.NewModuleAddress("xcontracttest-a").String(),
		authtypes.NewModuleAddress("xcontracttest-b").String(),
		stranger,
	}
	tfSubdenoms = []string{"a", "b", "x"}
	// These pass the tokenfactory denom check but not sdk.ValidateDenom.
	tfOddSubdenoms = []string{"a b", "x@y", strings.Repeat("l", 90)}
	tfAmounts      = []int64{0, 1, 7, 1000}
	// The gov module account is a mint and burn target the module refuses.
	tfTargets = append(append([]string{}, tfPool...), testutil.GovModuleAddr().String())
)

// tfModule compares x/tokenfactory with the x-tokenfactory contract.
// tfModule draws creates from subdenoms, and upper-case new admins when
// upperAdmins is set.
func tfModule(t *testing.T, subdenoms []string, upperAdmins bool) xcontracttest.Module {
	code, err := os.ReadFile(tfArtifact)
	if os.IsNotExist(err) {
		t.Skipf("missing %s", tfArtifact)
	}
	if err != nil {
		t.Fatal(err)
	}
	return xcontracttest.Module{
		Name: "x/tokenfactory",
		Setup: func(chain *app.NibiruApp, ctx sdk.Context) error {
			chain.TokenFactoryKeeper.BindWasm(&chain.WasmKeeper, func() []byte { return code })
			for _, addr := range tfPool {
				coins := sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000_000))
				if err := testapp.FundAccount(chain.BankKeeper, ctx, sdk.MustAccAddressFromBech32(addr), coins); err != nil {
					return err
				}
			}
			return nil
		},
		Activate: func(chain *app.NibiruApp, ctx sdk.Context) error {
			return chain.TokenFactoryKeeper.ActivateContract(ctx)
		},
		// The app router holds a keeper copy made before BindWasm.
		Router: func(chain *app.NibiruApp) *baseapp.MsgServiceRouter {
			router := baseapp.NewMsgServiceRouter()
			router.SetInterfaceRegistry(chain.InterfaceRegistry())
			tftypes.RegisterMsgServer(router, chain.TokenFactoryKeeper)
			return router
		},
		Project:  projectTF,
		Draw:     func(r *rand.Rand) xcontracttest.Step { return drawTFStep(r, subdenoms, upperAdmins) },
		Simplify: simplifyTFStep,
	}
}

func tfPick(r *rand.Rand, list []string) string { return list[r.Intn(len(list))] }

func tfDenoms() []string {
	var out []string
	for _, creator := range tfPool {
		for _, sub := range append(tfSubdenoms, tfOddSubdenoms...) {
			out = append(out, fmt.Sprintf("tf/%s/%s", creator, sub))
		}
	}
	return out
}

// projectTF is the parameters, each creator's denoms, and the admin and
// metadata of every denom the pool can create, plus unibi metadata.
func projectTF(chain *app.NibiruApp, ctx sdk.Context) any {
	k := chain.TokenFactoryKeeper
	params, err := k.Querier().Params(sdk.WrapSDKContext(ctx), &tftypes.QueryParamsRequest{})
	out := map[string]any{"params": params, "params error": err != nil}
	for _, creator := range tfPool {
		denoms, err := k.QueryDenoms(ctx, creator)
		out["denoms "+creator] = fmt.Sprint(denoms, err != nil)
	}
	for _, denom := range tfDenoms() {
		info, err := k.QueryDenomInfo(ctx, denom)
		if err != nil {
			out["info "+denom] = "error"
			continue
		}
		out["info "+denom] = info
	}
	unibi, _ := chain.BankKeeper.GetDenomMetaData(ctx, appconst.DENOM_UNIBI)
	out["metadata unibi"] = unibi
	return out
}

// tfDenom is mostly one of the sender's own denoms, so admin checks pass.
func tfDenom(r *rand.Rand, sender string) string {
	creator := sender
	if r.Intn(4) == 0 {
		creator = tfPick(r, tfPool)
	}
	return fmt.Sprintf("tf/%s/%s", creator, tfPick(r, tfSubdenoms))
}

func tfCoin(r *rand.Rand, sender string) sdk.Coin {
	denom := appconst.DENOM_UNIBI
	if r.Intn(5) != 0 {
		denom = tfDenom(r, sender)
	}
	return sdk.Coin{Denom: denom, Amount: sdkmath.NewInt(tfAmounts[r.Intn(len(tfAmounts))])}
}

func tfMetadata(r *rand.Rand, sender string) banktypes.Metadata {
	denom := tfDenom(r, sender)
	if r.Intn(6) == 0 {
		denom = appconst.DENOM_UNIBI
	}
	md := banktypes.Metadata{
		Description: "parity", Base: denom, Display: denom, Name: denom, Symbol: "PAR",
		DenomUnits: []*banktypes.DenomUnit{{Denom: denom, Exponent: 0}},
	}
	switch r.Intn(6) {
	case 0:
		md.DenomUnits = nil
	case 1:
		md.Display = "other"
	case 2:
		md.DenomUnits = append(md.DenomUnits, &banktypes.DenomUnit{Denom: "big" + tfPick(r, tfSubdenoms), Exponent: 6})
		md.Display = md.DenomUnits[1].Denom
	}
	return md
}

func drawTFStep(r *rand.Rand, subdenoms []string, upperAdmins bool) xcontracttest.Step {
	sender := tfPick(r, tfPool)
	target := func() string {
		if r.Intn(2) == 0 {
			return ""
		}
		return tfPick(r, tfTargets)
	}
	var msg sdk.Msg
	switch n := r.Intn(20); {
	case n < 2:
		return xcontracttest.Step{Advance: 5_000_000_000}
	case n < 6:
		msg = &tftypes.MsgCreateDenom{Sender: sender, Subdenom: tfPick(r, subdenoms)}
	case n < 10:
		msg = &tftypes.MsgMint{Sender: sender, Coin: tfCoin(r, sender), MintTo: target()}
	case n < 13:
		// Small burns from the sender, so some find a balance to burn.
		burn := &tftypes.MsgBurn{Sender: sender, Coin: tfCoin(r, sender)}
		if r.Intn(2) == 0 {
			burn.Coin.Amount = sdkmath.OneInt()
		}
		if r.Intn(4) == 0 {
			burn.BurnFrom = tfPick(r, append([]string{sender}, tfTargets...))
		}
		msg = burn
	case n < 15:
		admin := tfPick(r, tfTargets)
		if upperAdmins && r.Intn(3) == 0 {
			admin = strings.ToUpper(admin) // a valid bech32 spelling of the same account
		}
		msg = &tftypes.MsgChangeAdmin{Sender: sender, Denom: tfCoin(r, sender).Denom, NewAdmin: admin}
	case n < 17:
		msg = &tftypes.MsgSetDenomMetadata{Sender: sender, Metadata: tfMetadata(r, sender)}
	case n < 18:
		msg = &tftypes.MsgSudoSetDenomMetadata{Sender: sender, Metadata: tfMetadata(r, sender)}
	case n < 19:
		msg = &tftypes.MsgBurnNative{Sender: sender, Coin: tfCoin(r, sender)}
	default:
		authority := testutil.GovModuleAddr().String()
		if r.Intn(3) == 0 {
			authority = sender
		}
		msg = &tftypes.MsgUpdateModuleParams{
			Authority: authority,
			Params:    tftypes.ModuleParams{DenomCreationGasConsume: uint64(r.Intn(3)) * 1_000_000},
		}
	}
	return xcontracttest.Step{Msg: msg}
}

// simplifyTFStep uses the root sender and drops optional targets.
func simplifyTFStep(step xcontracttest.Step) []xcontracttest.Step {
	var out []xcontracttest.Step
	add := func(msg sdk.Msg) { out = append(out, xcontracttest.Step{Msg: msg}) }
	root := testutil.ADDR_SUDO_ROOT
	switch msg := step.Msg.(type) {
	case *tftypes.MsgCreateDenom:
		if msg.Sender != root {
			add(&tftypes.MsgCreateDenom{Sender: root, Subdenom: msg.Subdenom})
		}
	case *tftypes.MsgMint:
		if msg.MintTo != "" {
			c := *msg
			c.MintTo = ""
			add(&c)
		}
	case *tftypes.MsgBurn:
		if msg.BurnFrom != "" {
			c := *msg
			c.BurnFrom = ""
			add(&c)
		}
	}
	return out
}

func TestTokenFactoryParity(t *testing.T) {
	xcontracttest.Check(t, tfModule(t, tfSubdenoms, false), xcontracttest.Config{Seed: 1, Runs: 4, Steps: 40})
}

// TestTokenFactoryKnownDifferences pins two differences the contract adapter
// still has. When one is fixed, its case fails: move it into the parity test.
func TestTokenFactoryKnownDifferences(t *testing.T) {
	cfg := xcontracttest.Config{Seed: 1, Runs: 4, Steps: 40}
	// Native creates a denom that fails sdk.ValidateDenom; the adapter
	// rejects it when it validates the default metadata.
	odd := xcontracttest.Run(t, tfModule(t, tfOddSubdenoms, false), cfg)
	require.NotNil(t, odd)
	t.Log(odd)
	require.Len(t, odd.Steps, 1)
	require.IsType(t, &tftypes.MsgCreateDenom{}, odd.Steps[0].Msg)
	require.Equal(t, "error", odd.Field)
	// Native stores an upper-case new admin as given; the contract lowercases it.
	upper := xcontracttest.Run(t, tfModule(t, tfSubdenoms, true), xcontracttest.Config{Seed: 1, Runs: 5, Steps: 60})
	require.NotNil(t, upper)
	t.Log(upper)
	require.Len(t, upper.Steps, 2)
	require.IsType(t, &tftypes.MsgChangeAdmin{}, upper.Steps[1].Msg)
}
