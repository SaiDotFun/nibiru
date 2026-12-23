package transfer

import (
	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/internal/retired"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func (*MsgTransfer) ValidateBasic() error { return retired.Err }

func (m *MsgTransfer) GetSigners() []sdk.AccAddress { return retired.Signers(m.Sender) }

// MsgServiceDesc returns the retired Msg service, for type registration only.
func MsgServiceDesc() *grpc.ServiceDesc { return &_Msg_serviceDesc }
