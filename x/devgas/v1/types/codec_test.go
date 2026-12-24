package types

import (
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/stretchr/testify/require"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
)

type CodecTestSuite struct {
	suite.Suite
}

func TestCodecSuite(t *testing.T) {
	suite.Run(t, new(CodecTestSuite))
}

func (suite *CodecTestSuite) TestRegisterInterfaces() {
	registry := codectypes.NewInterfaceRegistry()
	registry.RegisterInterface(sdk.MsgInterfaceProtoName, (*sdk.Msg)(nil))
	RegisterInterfaces(registry)

	impls := registry.ListImplementations(sdk.MsgInterfaceProtoName)
	suite.Require().Equal(4, len(impls))
	suite.Require().ElementsMatch([]string{
		"/nibiru.devgas.v1.MsgRegisterFeeShare",
		"/nibiru.devgas.v1.MsgCancelFeeShare",
		"/nibiru.devgas.v1.MsgUpdateFeeShare",
		"/nibiru.devgas.v1.MsgUpdateParams",
	}, impls)
}

// Historical TxMsgData contains Any values even after the RPC service disappears.
func TestHistoricalMessageResponses(t *testing.T) {
	registry := codectypes.NewInterfaceRegistry()
	RegisterInterfaces(registry)
	for name, expected := range map[string]tx.MsgResponse{
		"RegisterFeeShare": &MsgRegisterFeeShareResponse{},
		"CancelFeeShare":   &MsgCancelFeeShareResponse{},
		"UpdateFeeShare":   &MsgUpdateFeeShareResponse{},
		"UpdateParams":     &MsgUpdateParamsResponse{},
	} {
		var response tx.MsgResponse
		wire := &codectypes.Any{TypeUrl: "/nibiru.devgas.v1.Msg" + name + "Response"}
		require.NoError(t, registry.UnpackAny(wire, &response))
		require.IsType(t, expected, response)
	}
}
