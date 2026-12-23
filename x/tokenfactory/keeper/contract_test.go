package keeper_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"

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
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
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
	k.BindWasm(&s.app.WasmKeeper, func() []byte { return code })
	s.Require().NoError(k.ActivateContract(ctx))
	addr, active := k.ContractAddr(ctx)
	s.Require().True(active)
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
	contract, _ := s.activateContract(wasmCtx)
	s.Require().Equal(s.keeper.ExportGenesis(goCtx), contract.ExportGenesis(wasmCtx))
	s.Require().NoError(contract.ActivateContract(wasmCtx), "activation is idempotent")
	legacy := wasmCtx.KVStore(s.app.GetKey(types.StoreKey)).Iterator(nil, nil)
	s.False(legacy.Valid(), "activation must delete the module's own state")
	s.Require().NoError(legacy.Close())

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
		{"create odd", &types.MsgCreateDenom{Sender: root, Subdenom: "a b"}, ""},
		{"create odd twice", &types.MsgCreateDenom{Sender: root, Subdenom: "a b"}, "attempting to create denom that is already registered"},
		{"create long", &types.MsgCreateDenom{Sender: root, Subdenom: strings.Repeat("l", 200)}, ""},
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
		{"upper-case new admin", &types.MsgChangeAdmin{Sender: admin, Denom: nusd, NewAdmin: strings.ToUpper(admin)}, ""},
		{"admin text must match", &types.MsgMint{Sender: admin, Coin: coin(nusd, 1)}, "sender must be admin"},
		{"admin text must match to change", &types.MsgChangeAdmin{Sender: admin, Denom: nusd, NewAdmin: admin}, "only the current admin"},
		{"upper-case admin mints", &types.MsgMint{Sender: strings.ToUpper(admin), Coin: coin(nusd, 3)}, ""},
		{"upper-case admin burns", &types.MsgBurn{Sender: strings.ToUpper(admin), Coin: coin(nusd, 2)}, ""},
		{"upper-case admin hands over", &types.MsgChangeAdmin{Sender: strings.ToUpper(admin), Denom: nusd, NewAdmin: admin}, ""},

		{"gov funded", &types.MsgMint{Sender: gov, Coin: coin(denomOf(gov, "a"), 5), MintTo: holder}, ""},
		{"gov cannot burn from itself", &types.MsgBurn{Sender: gov, Coin: coin(denomOf(gov, "a"), 1)}, types.ErrBlockedAddress.Error()},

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
		s.ElementsMatch(s.queryDenoms(s.keeper, goCtx, creator), s.queryDenoms(contract, wasmCtx, creator))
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

	s.Run("genesis restores a registered contract", func() {
		ctx, _ := wasmCtx.CacheContext()
		genesis := contract.ExportGenesis(ctx)
		contract.InitGenesis(ctx, *genesis)
		s.Require().NoError(contract.InitContract(ctx, false))
		legacy := ctx.KVStore(s.app.GetKey(types.StoreKey)).Iterator(nil, nil)
		s.False(legacy.Valid())
		s.Require().NoError(legacy.Close())

		genesis.FactoryDenoms[0].AuthorityMetadata.Admin = stranger
		contract.InitGenesis(ctx, *genesis)
		s.ErrorContains(contract.InitContract(ctx, false), "differs from legacy state")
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
	bound.BindWasm(&s.app.WasmKeeper, nil)
	gas := func(k tfkeeper.Keeper) uint64 {
		ctx, _ := s.ctx.CacheContext()
		ctx = ctx.WithGasMeter(sdk.NewGasMeter(5_000_000))
		_, err := k.CreateDenom(sdk.WrapSDKContext(ctx), &types.MsgCreateDenom{Sender: sender, Subdenom: "nusd"})
		s.Require().NoError(err)
		return ctx.GasMeter().GasConsumed()
	}
	s.Equal(gas(s.keeper), gas(bound))

	_, err := bound.ChangeAdmin(s.GoCtx(), &types.MsgChangeAdmin{Sender: sender, Denom: "tf/" + sender + "/none", NewAdmin: sender})
	s.ErrorIs(err, types.ErrGetAdmin, "block results include the error code")
}

// TestDirectExecution covers accounts that call the contract with JSON.
func (s *TestSuite) TestDirectExecution() {
	_, addrs := testutil.PrivKeyAddressPairs(3)
	admin, holder, stranger := addrs[0], addrs[1], addrs[2]
	s.GrantSudo(admin.String())
	_, contract := s.activateContract(s.ctx)
	denom := types.TFDenom{Creator: admin.String(), Subdenom: "nusd"}.Denom().String()
	run := func(ctx sdk.Context, sender sdk.AccAddress, msg string) error {
		cache, commit := ctx.CacheContext()
		_, err := wasmkeeper.NewDefaultPermissionKeeper(&s.app.WasmKeeper).
			Execute(cache, contract, sender, []byte(msg), nil)
		if err == nil {
			commit()
		}
		return err
	}
	err := run(s.ctx, admin, `{"create_denom":{"subdenom":"nusd"}}`)
	if errors.Is(err, wasmtypes.ErrUnknownMsg) {
		s.T().Skip("the app does not wire system contract grants yet")
	}
	s.Require().NoError(err)
	_, found := s.app.BankKeeper.GetDenomMetaData(s.ctx, denom)
	s.True(found)

	mint := `{"mint":{"denom":"` + denom + `","amount":"5","mint_to":"` + holder.String() + `"}}`
	s.ErrorContains(run(s.ctx, stranger, mint), "sender must be admin")
	s.Require().NoError(run(s.ctx, admin, mint))
	s.Require().NoError(run(s.ctx, admin, `{"burn":{"denom":"`+denom+`","amount":"2","burn_from":"`+holder.String()+`"}}`))
	s.EqualValues(3, s.app.BankKeeper.GetBalance(s.ctx, holder, denom).Amount.Int64())

	s.Require().NoError(run(s.ctx, admin, `{"mint":{"denom":"`+denom+`","amount":"4","mint_to":"`+contract.String()+`"}}`))
	s.Require().NoError(run(s.ctx, admin, `{"burn":{"denom":"`+denom+`","amount":"1","burn_from":"`+contract.String()+`"}}`))
	s.EqualValues(3, s.app.BankKeeper.GetBalance(s.ctx, contract, denom).Amount.Int64())
	gov := testutil.GovModuleAddr().String()
	s.ErrorContains(run(s.ctx, admin, `{"mint":{"denom":"`+denom+`","amount":"4","mint_to":"`+gov+`"}}`), "may not mint to")

	// Other coins burn only from the sender of the running message.
	s.Require().NoError(testapp.FundAccount(s.app.BankKeeper, s.ctx, holder,
		sdk.NewCoins(sdk.NewInt64Coin("unibi", 10))))
	burn := `{"burn_native":{"denom":"unibi","amount":"4"}}`
	s.ErrorContains(run(s.ctx, holder, burn), "is not the signer of this call")
	_, err = wasmkeeper.NewMsgServerImpl(&s.app.WasmKeeper).ExecuteContract(s.GoCtx(), &wasmtypes.MsgExecuteContract{
		Sender: holder.String(), Contract: contract.String(), Msg: []byte(burn),
	})
	s.Require().NoError(err)
	s.EqualValues(6, s.app.BankKeeper.GetBalance(s.ctx, holder, "unibi").Amount.Int64())
}

// TestActivateWithOtherContracts activates the way a joint upgrade does.
func (s *TestSuite) TestActivateWithOtherContracts() {
	jointCtx, _ := s.ctx.CacheContext()
	aloneCtx, _ := s.ctx.CacheContext()
	k, addr := s.activateContract(aloneCtx)
	s.Require().ErrorIs(k.GrantContract(jointCtx), wasmtypes.ErrNotFound)
	s.Require().NoError(xcontract.ActivateAll(jointCtx, k.Contract()))
	s.Require().NoError(k.GrantContract(jointCtx))

	joint, active := k.ContractAddr(jointCtx)
	s.Require().True(active)
	s.Equal(addr, joint)
	s.Equal(k.ExportGenesis(aloneCtx), k.ExportGenesis(jointCtx))
	grant := s.app.WasmKeeper.XGrantOf(jointCtx, tfkeeper.ContractRole)
	s.Equal(s.app.WasmKeeper.XGrantOf(aloneCtx, tfkeeper.ContractRole), grant)
	s.Equal([]string{"tf/*"}, grant.BurnFromAny)
}
