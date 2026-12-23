package channel

import (
	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/internal/retired"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func (*MsgChannelOpenInit) ValidateBasic() error { return retired.Err }

func (m *MsgChannelOpenInit) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgChannelOpenTry) ValidateBasic() error { return retired.Err }

func (m *MsgChannelOpenTry) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgChannelOpenAck) ValidateBasic() error { return retired.Err }

func (m *MsgChannelOpenAck) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgChannelOpenConfirm) ValidateBasic() error { return retired.Err }

func (m *MsgChannelOpenConfirm) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgChannelCloseInit) ValidateBasic() error { return retired.Err }

func (m *MsgChannelCloseInit) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgChannelCloseConfirm) ValidateBasic() error { return retired.Err }

func (m *MsgChannelCloseConfirm) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgRecvPacket) ValidateBasic() error { return retired.Err }

func (m *MsgRecvPacket) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgTimeout) ValidateBasic() error { return retired.Err }

func (m *MsgTimeout) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgTimeoutOnClose) ValidateBasic() error { return retired.Err }

func (m *MsgTimeoutOnClose) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgAcknowledgement) ValidateBasic() error { return retired.Err }

func (m *MsgAcknowledgement) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

// MsgServiceDesc returns the retired Msg service, for type registration only.
func MsgServiceDesc() *grpc.ServiceDesc { return &_Msg_serviceDesc }
