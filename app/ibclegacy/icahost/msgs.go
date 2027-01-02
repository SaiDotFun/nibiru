package icahost

import (
	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/internal/retired"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func (*MsgModuleQuerySafe) ValidateBasic() error { return retired.Err }

func (m *MsgModuleQuerySafe) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

// MsgServiceDesc returns the retired Msg service, for type registration only.
func MsgServiceDesc() *grpc.ServiceDesc { return &_Msg_serviceDesc }
