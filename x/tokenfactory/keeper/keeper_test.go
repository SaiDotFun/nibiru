package keeper_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/suite"

	tfkeeper "github.com/NibiruChain/nibiru/v2/x/tokenfactory/keeper"
	tftypes "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

var _ suite.SetupTestSuite = (*TestSuite)(nil)

type TestSuite struct {
	suite.Suite

	ctx       sdk.Context
	app       *app.NibiruApp
	encConfig app.EncodingConfig

	keeper  tfkeeper.Keeper
	querier tfkeeper.Querier

	genesis tftypes.GenesisState
}

// genesisApp is one app at genesis for the whole package. Creating an app
// wires every module and compiles the x-consensus contract.
var genesisApp = sync.OnceValues(testapp.NewNibiruTestAppAndContext)

// setup returns the shared app and a context on its own branch of the genesis
// state, which is never written back. A test that commits blocks needs its own
// app.
func setup() (*app.NibiruApp, sdk.Context) {
	nibiru, genesis := genesisApp()
	return nibiru, testapp.BranchState(genesis)
}

func TestKeeperTestSuite(t *testing.T) {
	suite.Run(t, new(TestSuite))
}

// SetupTest: Runs before each test in the suite. It gives the test its own
// branch of the genesis state.
func (s *TestSuite) SetupTest() {
	s.encConfig = app.MakeEncodingConfig()
	s.app, s.ctx = setup()
	s.keeper = s.app.TokenFactoryKeeper
	s.genesis = *tftypes.DefaultGenesis()
	s.querier = s.keeper.Querier()
}

func (s *TestSuite) HandleMsg(txMsg sdk.Msg) (err error) {
	goCtx := sdk.WrapSDKContext(s.ctx)
	switch txMsg := txMsg.(type) {
	case *tftypes.MsgCreateDenom:
		_, err = s.app.TokenFactoryKeeper.CreateDenom(goCtx, txMsg)
	case *tftypes.MsgMint:
		_, err = s.app.TokenFactoryKeeper.Mint(goCtx, txMsg)
	case *tftypes.MsgBurn:
		_, err = s.app.TokenFactoryKeeper.Burn(goCtx, txMsg)
	case *tftypes.MsgChangeAdmin:
		_, err = s.app.TokenFactoryKeeper.ChangeAdmin(goCtx, txMsg)
	case *tftypes.MsgSetDenomMetadata:
		_, err = s.app.TokenFactoryKeeper.SetDenomMetadata(goCtx, txMsg)
	case *tftypes.MsgSudoSetDenomMetadata:
		_, err = s.app.TokenFactoryKeeper.SudoSetDenomMetadata(goCtx, txMsg)
	case *tftypes.MsgBurnNative:
		_, err = s.app.TokenFactoryKeeper.BurnNative(goCtx, txMsg)
	default:
		err = fmt.Errorf("unknown message type: %t", txMsg)
	}
	return err
}

func (s *TestSuite) GrantSudo(addr string) {
	sudoers, err := s.app.SudoKeeper.Sudoers.Get(s.ctx)
	s.Require().NoError(err)
	sudoers.Root = addr
	s.app.SudoKeeper.Sudoers.Set(s.ctx, sudoers)
}

func (s *TestSuite) GoCtx() context.Context { return sdk.WrapSDKContext(s.ctx) }
