package wasmclient

import (
	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/internal/retired"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func (*MsgStoreCode) ValidateBasic() error { return retired.Err }

func (m *MsgStoreCode) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgRemoveChecksum) ValidateBasic() error { return retired.Err }

func (m *MsgRemoveChecksum) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

func (*MsgMigrateContract) ValidateBasic() error { return retired.Err }

func (m *MsgMigrateContract) GetSigners() []sdk.AccAddress { return retired.Signers(m.Signer) }

// MsgServiceDesc returns the retired Msg service, for type registration only.
func MsgServiceDesc() *grpc.ServiceDesc { return &_Msg_serviceDesc }
