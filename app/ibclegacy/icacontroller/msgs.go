package icacontroller

import (
	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/internal/retired"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func (*MsgRegisterInterchainAccount) ValidateBasic() error { return retired.Err }

func (m *MsgRegisterInterchainAccount) GetSigners() []sdk.AccAddress { return retired.Signers(m.Owner) }

func (*MsgSendTx) ValidateBasic() error { return retired.Err }

func (m *MsgSendTx) GetSigners() []sdk.AccAddress { return retired.Signers(m.Owner) }

// MsgServiceDesc returns the retired Msg service, for type registration only.
func MsgServiceDesc() *grpc.ServiceDesc { return &_Msg_serviceDesc }
