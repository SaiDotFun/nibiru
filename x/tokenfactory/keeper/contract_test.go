package keeper_test

import (
	"encoding/json"
	"os"
	"path/filepath"

	sdkmath "cosmossdk.io/math"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	tfkeeper "github.com/NibiruChain/nibiru/v2/x/tokenfactory/keeper"
	"github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	contractArtifact = "../../../wasm-contracts/artifacts/x_tokenfactory.wasm"
	contractBuild    = "just rs optimizer build --manifest-path Cargo.toml " +
		"-p x-tokenfactory --output-dir wasm-contracts/artifacts"
)

// activateContract moves the module's state in ctx to a registered instance.
func (s *TestSuite) activateContract(ctx sdk.Context) (tfkeeper.Keeper, sdk.AccAddress) {
	code, err := os.ReadFile(filepath.FromSlash(contractArtifact))
	if os.IsNotExist(err) {
		s.T().Skipf("missing contract artifact; build it with %q", contractBuild)
	}
	s.Require().NoError(err)

	k := s.keeper
	k.BindWasm(&s.app.WasmKeeper)
	msg, err := json.Marshal(k.ContractSnapshot(ctx))
	s.Require().NoError(err)

	creator := authtypes.NewModuleAddress("x-tokenfactory-adapter")
	wasm := wasmkeeper.NewGovPermissionKeeper(&s.app.WasmKeeper)
	codeID, _, err := wasm.Create(ctx, creator, code, &wasmtypes.AccessConfig{
		Permission: wasmtypes.AccessTypeNobody,
	})
	s.Require().NoError(err)
	addr, _, err := wasm.Instantiate(ctx, codeID, creator, nil, msg, "x-tokenfactory", nil)
	s.Require().NoError(err)
	s.Require().NoError(s.app.WasmKeeper.RegisterXContract(ctx, tfkeeper.ContractRole, addr))
	s.Require().NoError(wasm.PinCode(ctx, codeID))
	return k, addr
}

func handleMsg(k tfkeeper.Keeper, ctx sdk.Context, txMsg sdk.Msg) (resp any, err error) {
	goCtx := sdk.WrapSDKContext(ctx)
	switch txMsg := txMsg.(type) {
	case *types.MsgCreateDenom:
		return k.CreateDenom(goCtx, txMsg)
	case *types.MsgMint:
		return k.Mint(goCtx, txMsg)
	case *types.MsgBurn:
		return k.Burn(goCtx, txMsg)
	case *types.MsgChangeAdmin:
		return k.ChangeAdmin(goCtx, txMsg)
	case *types.MsgSetDenomMetadata:
		return k.SetDenomMetadata(goCtx, txMsg)
	case *types.MsgSudoSetDenomMetadata:
		return k.SudoSetDenomMetadata(goCtx, txMsg)
	case *types.MsgBurnNative:
		return k.BurnNative(goCtx, txMsg)
	case *types.MsgUpdateModuleParams:
		return k.UpdateModuleParams(goCtx, txMsg)
	default:
		panic("unknown message")
	}
}

// TestContractMatchesModule sends the same messages to the Go module and to
// the contract, starting from the same state.
func (s *TestSuite) TestContractMatchesModule() {
	_, addrs := testutil.PrivKeyAddressPairs(5)
	root, oper, admin, holder, stranger := addrs[0].String(), addrs[1].String(),
		addrs[2].String(), addrs[3].String(), addrs[4].String()
	gov := testutil.GovModuleAddr().String()
	blocked := authtypes.NewModuleAddress(sudo.ModuleName).String()

	s.app.SudoKeeper.Sudoers.Set(s.ctx, sudo.Sudoers{
		Root: root,
		Roles: []sudo.RoleMembers{
			{Role: sudo.RoleTFOper, Members: []string{oper}},
			{Role: sudo.RoleChainParams, Members: []string{stranger}},
		},
	})
	s.Require().NoError(testapp.FundAccount(s.app.BankKeeper, s.ctx, addrs[3],
		sdk.NewCoins(sdk.NewInt64Coin("unibi", 123))))

	denomOf := func(creator, subdenom string) string {
		return types.TFDenom{Creator: creator, Subdenom: subdenom}.Denom().String()
	}
	coin := func(denom string, amount int64) sdk.Coin {
		return sdk.Coin{Denom: denom, Amount: sdkmath.NewInt(amount)}
	}
	metadata := func(base string) banktypes.Metadata {
		return banktypes.Metadata{
			Description: "US Dollar",
			DenomUnits: []*banktypes.DenomUnit{
				{Denom: base, Aliases: []string{"unusd"}},
				{Denom: "USD", Exponent: 6},
			},
			Base: base, Display: "USD", Name: "USD", Symbol: "USD",
			URI: "https://example.com/usd", URIHash: "b5981177",
		}
	}
	old, abandoned, nusd := denomOf(root, "old"), denomOf(root, "abandoned"), denomOf(oper, "nusd")

	// State that exists before the contract takes over.
	for _, subdenom := range []string{"old", "abandoned"} {
		_, err := s.keeper.CreateDenom(s.GoCtx(), &types.MsgCreateDenom{Sender: root, Subdenom: subdenom})
		s.Require().NoError(err)
	}
	genesis := s.keeper.ExportGenesis(s.ctx)
	for i := range genesis.FactoryDenoms {
		if genesis.FactoryDenoms[i].Denom == abandoned {
			genesis.FactoryDenoms[i].AuthorityMetadata.Admin = ""
		}
	}
	s.keeper.InitGenesis(s.ctx, *genesis)

	goCtx, _ := s.ctx.CacheContext()
	wasmCtx, _ := s.ctx.CacheContext()
	contract, contractAddr := s.activateContract(wasmCtx)
	s.Require().Equal(s.keeper.ExportGenesis(goCtx), contract.ExportGenesis(wasmCtx))

	for _, tc := range []struct {
		name    string
		msg     sdk.Msg
		wantErr string // expected text of the contract's error
	}{
		{"root creates", &types.MsgCreateDenom{Sender: root, Subdenom: "a"}, ""},
		{"gov creates", &types.MsgCreateDenom{Sender: gov, Subdenom: "a"}, ""},
		{"tf_oper creates", &types.MsgCreateDenom{Sender: oper, Subdenom: "nusd"}, ""},
		{"other role cannot create", &types.MsgCreateDenom{Sender: stranger, Subdenom: "a"}, "invalid signing authority"},
		{"create twice", &types.MsgCreateDenom{Sender: oper, Subdenom: "nusd"}, "attempting to create denom that is already registered"},
		{"create imported", &types.MsgCreateDenom{Sender: root, Subdenom: "old"}, "attempting to create denom that is already registered"},
		{"create empty", &types.MsgCreateDenom{Sender: root}, "denom format error"},
		{"create with slash", &types.MsgCreateDenom{Sender: root, Subdenom: "a/b"}, "denom format error"},
		{"create nil", (*types.MsgCreateDenom)(nil), "nil msg"},

		{"mint to self", &types.MsgMint{Sender: oper, Coin: coin(nusd, 69_420)}, ""},
		{"mint to other", &types.MsgMint{Sender: oper, Coin: coin(nusd, 1_000), MintTo: holder}, ""},
		{"mint imported", &types.MsgMint{Sender: root, Coin: coin(old, 5)}, ""},
		{"mint abandoned", &types.MsgMint{Sender: root, Coin: coin(abandoned, 5)}, "sender must be admin"},
		{"mint not admin", &types.MsgMint{Sender: root, Coin: coin(nusd, 1)}, "sender must be admin"},
		{"mint unknown", &types.MsgMint{Sender: oper, Coin: coin(denomOf(oper, "none"), 1)}, "denom not found"},
		{"mint zero", &types.MsgMint{Sender: oper, Coin: coin(nusd, 0)}, "invalid coins"},
		{"mint unibi", &types.MsgMint{Sender: root, Coin: coin("unibi", 1)}, "denom format error"},
		{"mint to blocked", &types.MsgMint{Sender: oper, Coin: coin(nusd, 1), MintTo: blocked}, types.ErrBlockedAddress.Error()},
		{"mint to gov", &types.MsgMint{Sender: oper, Coin: coin(nusd, 1), MintTo: gov}, types.ErrBlockedAddress.Error()},

		{"burn own", &types.MsgBurn{Sender: oper, Coin: coin(nusd, 420)}, ""},
		{"burn from other", &types.MsgBurn{Sender: oper, Coin: coin(nusd, 1), BurnFrom: holder}, ""},
		{"burn not admin", &types.MsgBurn{Sender: holder, Coin: coin(nusd, 1)}, "sender must be admin"},
		{"burn too much", &types.MsgBurn{Sender: oper, Coin: coin(nusd, 1_000_000)}, "insufficient funds"},
		{"burn from blocked", &types.MsgBurn{Sender: oper, Coin: coin(nusd, 1), BurnFrom: blocked}, types.ErrBlockedAddress.Error()},
		{"burn from gov", &types.MsgBurn{Sender: oper, Coin: coin(nusd, 1), BurnFrom: gov}, types.ErrBlockedAddress.Error()},

		{"burn native", &types.MsgBurnNative{Sender: holder, Coin: coin("unibi", 23)}, ""},
		{"burn native tf denom", &types.MsgBurnNative{Sender: holder, Coin: coin(nusd, 9)}, ""},
		{"burn native too much", &types.MsgBurnNative{Sender: holder, Coin: coin("unibi", 101)}, "spendable balance 100unibi is smaller than 101unibi: insufficient funds"},

		{"set metadata", &types.MsgSetDenomMetadata{Sender: oper, Metadata: metadata(nusd)}, ""},
		{"set metadata not admin", &types.MsgSetDenomMetadata{Sender: root, Metadata: metadata(nusd)}, "sender must be admin"},
		{"set metadata unknown", &types.MsgSetDenomMetadata{Sender: oper, Metadata: metadata("ust")}, "denom not found"},
		{"sudo metadata", &types.MsgSudoSetDenomMetadata{Sender: root, Metadata: metadata("ibc/F082B65C")}, ""},
		{"sudo metadata tf_oper", &types.MsgSudoSetDenomMetadata{Sender: oper, Metadata: metadata(old)}, ""},
		{"sudo metadata gov", &types.MsgSudoSetDenomMetadata{Sender: gov, Metadata: metadata(old)}, sudo.ErrUnauthorized.Error()},

		{"change admin not admin", &types.MsgChangeAdmin{Sender: root, Denom: nusd, NewAdmin: root}, "only the current admin can set a new admin"},
		{"change admin unknown", &types.MsgChangeAdmin{Sender: root, Denom: denomOf(root, "none"), NewAdmin: root}, "denom not found"},
		{"change admin", &types.MsgChangeAdmin{Sender: oper, Denom: nusd, NewAdmin: admin}, ""},
		{"old admin cannot mint", &types.MsgMint{Sender: oper, Coin: coin(nusd, 1)}, "sender must be admin"},
		{"new admin mints", &types.MsgMint{Sender: admin, Coin: coin(nusd, 7), MintTo: holder}, ""},

		{"params not gov", &types.MsgUpdateModuleParams{Authority: root, Params: types.DefaultModuleParams()}, govtypes.ErrInvalidSigner.Error()},
		{"params", &types.MsgUpdateModuleParams{Authority: gov, Params: types.ModuleParams{DenomCreationGasConsume: 69_420}}, ""},
	} {
		s.Run(tc.name, func() {
			// Each message commits only on success, as in a transaction.
			run := func(k tfkeeper.Keeper, parent sdk.Context) (any, sdk.Events, error) {
				ctx, commit := parent.WithEventManager(sdk.NewEventManager()).CacheContext()
				resp, err := handleMsg(k, ctx, tc.msg)
				if err != nil {
					return nil, nil, err
				}
				commit()
				return resp, ctx.EventManager().Events(), nil
			}
			goResp, goEvents, goErr := run(s.keeper, goCtx)
			wasmResp, wasmEvents, wasmErr := run(contract, wasmCtx)
			if tc.wantErr != "" {
				s.Error(goErr)
				s.ErrorContains(wasmErr, tc.wantErr)
				return
			}
			s.Require().NoError(goErr)
			s.Require().NoError(wasmErr)
			s.Equal(goResp, wasmResp)
			s.Equal(goEvents, wasmEvents)
		})
	}

	s.Equal(s.keeper.ExportGenesis(goCtx), contract.ExportGenesis(wasmCtx))
	s.Equal(s.app.BankKeeper.ExportGenesis(goCtx), s.app.BankKeeper.ExportGenesis(wasmCtx))
	for _, creator := range []string{root, oper, gov, stranger} {
		s.ElementsMatch(s.keeper.QueryDenoms(goCtx, creator), s.queryDenoms(contract, wasmCtx, creator))
	}
	for _, denom := range []string{old, abandoned, nusd} {
		want, err := s.keeper.QueryDenomInfo(goCtx, denom)
		s.Require().NoError(err)
		got, err := contract.QueryDenomInfo(wasmCtx, denom)
		s.Require().NoError(err)
		s.Equal(want, got)
	}
	_, err := contract.QueryDenomInfo(wasmCtx, denomOf(root, "none"))
	s.Error(err)
	params, err := contract.Querier().Params(sdk.WrapSDKContext(wasmCtx), &types.QueryParamsRequest{})
	s.Require().NoError(err)
	s.EqualValues(69_420, params.Params.DenomCreationGasConsume)

	s.Run("host operations need the module's callback", func() {
		// A direct execution has no grant, so its bank operation must fail.
		_, err := wasmkeeper.NewDefaultPermissionKeeper(&s.app.WasmKeeper).Execute(
			wasmCtx, contractAddr, addrs[2], []byte(`{"mint":{"denom":"`+nusd+`","amount":"1"}}`), nil)
		s.ErrorContains(err, wasmtypes.ErrUnknownMsg.Error())
	})

	s.Run("the signer pays for the contract's gas", func() {
		msg := &types.MsgMint{Sender: admin, Coin: coin(nusd, 1)}
		ctx, _ := wasmCtx.CacheContext()
		ctx = ctx.WithGasMeter(sdk.NewGasMeter(5_000_000))
		_, err := contract.Mint(sdk.WrapSDKContext(ctx), msg)
		s.Require().NoError(err)
		used := ctx.GasMeter().GasConsumed()
		s.T().Logf("mint through the contract used %d gas", used)

		supply := s.app.BankKeeper.GetSupply(wasmCtx, nusd)
		ctx = wasmCtx.WithGasMeter(sdk.NewGasMeter(used / 2))
		_, err = contract.Mint(sdk.WrapSDKContext(ctx), msg)
		s.ErrorContains(err, "exceeded gas limit")
		s.Equal(used/2, ctx.GasMeter().GasConsumed())
		s.Equal(supply, s.app.BankKeeper.GetSupply(wasmCtx, nusd))
	})
}

func (s *TestSuite) queryDenoms(k tfkeeper.Keeper, ctx sdk.Context, creator string) []string {
	resp, err := k.Querier().Denoms(sdk.WrapSDKContext(ctx), &types.QueryDenomsRequest{Creator: creator})
	s.Require().NoError(err)
	return resp.Denoms
}

// TestBoundKeeperIsUnchangedBeforeActivation checks that binding Wasm alone
// affects neither results nor gas.
func (s *TestSuite) TestBoundKeeperIsUnchangedBeforeActivation() {
	sender := testutil.NewAccAddress().String()
	s.GrantSudo(sender)
	bound := s.keeper
	bound.BindWasm(&s.app.WasmKeeper)
	gas := func(k tfkeeper.Keeper) uint64 {
		ctx, _ := s.ctx.CacheContext()
		ctx = ctx.WithGasMeter(sdk.NewGasMeter(5_000_000))
		_, err := k.CreateDenom(sdk.WrapSDKContext(ctx), &types.MsgCreateDenom{Sender: sender, Subdenom: "nusd"})
		s.Require().NoError(err)
		return ctx.GasMeter().GasConsumed()
	}
	s.Equal(gas(s.keeper), gas(bound))
}
