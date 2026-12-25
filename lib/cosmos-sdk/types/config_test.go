package types_test

import (
	"testing"

	"github.com/stretchr/testify/suite"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

type configTestSuite struct {
	suite.Suite
}

func TestConfigTestSuite(t *testing.T) {
	suite.Run(t, new(configTestSuite))
}

func (s *configTestSuite) TestConfig_SetCoinType() {
	config := sdk.NewConfig()
	config.SetCoinType(1)
	s.Require().Equal(uint32(1), config.GetCoinType())
	config.SetCoinType(99)
	s.Require().Equal(uint32(99), config.GetCoinType())

	config.Seal()
	s.Require().Panics(func() { config.SetCoinType(99) })
}

func (s *configTestSuite) TestKeyringServiceName() {
	s.Require().Equal(sdk.DefaultKeyringServiceName, sdk.KeyringServiceName())
}
