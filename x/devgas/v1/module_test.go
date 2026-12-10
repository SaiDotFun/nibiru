package devgas_test

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/app"
	devgas "github.com/NibiruChain/nibiru/v2/x/devgas/v1"
	devgastypes "github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
)

func (s *GenesisTestSuite) TestAppModule() {
	s.SetupTest()
	appModule := devgas.NewAppModule(
		s.app.DevGasKeeper,
		s.app.AccountKeeper,
	)

	s.NotPanics(func() {
		s.T().Log("begin and end block")
		appModule.BeginBlock(s.ctx, sdk.RequestBeginBlock{})
		appModule.EndBlock(s.ctx, sdk.RequestEndBlock{})

		s.T().Log("AppModule.ExportGenesis")
		cdc := s.app.AppCodec()
		jsonBz := appModule.ExportGenesis(s.ctx, cdc)

		genState := new(devgastypes.GenesisState)
		err := cdc.UnmarshalJSON(jsonBz, genState)
		s.NoError(err)
		s.EqualValues(s.genesis, *genState)

		s.T().Log("AppModuleBasic.ValidateGenesis")
		encCfg := app.MakeEncodingConfig()
		err = appModule.ValidateGenesis(cdc, encCfg.TxConfig, jsonBz)
		s.NoError(err)

		s.T().Log("CLI commands")
		s.NotNil(appModule.GetTxCmd())
		s.NotNil(appModule.GetQueryCmd())
		s.NotEmpty(appModule.QuerierRoute())
	})
}
