package transfer

import (
	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/internal/retired"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
)

// TransferAuthorization stays decodable so that stored authz grants load.
// It never accepts a message.
var _ authz.Authorization = (*TransferAuthorization)(nil)

func (*TransferAuthorization) MsgTypeURL() string {
	return "/ibc.applications.transfer.v1.MsgTransfer"
}

func (*TransferAuthorization) Accept(sdk.Context, sdk.Msg) (authz.AcceptResponse, error) {
	return authz.AcceptResponse{}, retired.Err
}

func (*TransferAuthorization) ValidateBasic() error { return retired.Err }
