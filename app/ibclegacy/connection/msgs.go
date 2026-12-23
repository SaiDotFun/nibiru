package connection

import (
	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/internal/retired"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func (*MsgConnectionOpenInit) ValidateBasic() error { return retired.Err }

func (m *MsgConnectionOpenInit) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgConnectionOpenTry) ValidateBasic() error { return retired.Err }

func (m *MsgConnectionOpenTry) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgConnectionOpenAck) ValidateBasic() error { return retired.Err }

func (m *MsgConnectionOpenAck) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgConnectionOpenConfirm) ValidateBasic() error { return retired.Err }

func (m *MsgConnectionOpenConfirm) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

// MsgServiceDesc returns the retired Msg service, for type registration only.
func MsgServiceDesc() *grpc.ServiceDesc { return &_Msg_serviceDesc }
