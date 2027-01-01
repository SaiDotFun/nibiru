package client

import (
	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/internal/retired"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func (*MsgCreateClient) ValidateBasic() error { return retired.Err }

func (m *MsgCreateClient) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgUpdateClient) ValidateBasic() error { return retired.Err }

func (m *MsgUpdateClient) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgUpgradeClient) ValidateBasic() error { return retired.Err }

func (m *MsgUpgradeClient) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgSubmitMisbehaviour) ValidateBasic() error { return retired.Err }

func (m *MsgSubmitMisbehaviour) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

// MsgServiceDesc returns the retired Msg service, for type registration only.
func MsgServiceDesc() *grpc.ServiceDesc { return &_Msg_serviceDesc }
