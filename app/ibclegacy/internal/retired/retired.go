// Package retired holds the shared behavior of retired IBC message types.
package retired

import (
	"errors"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// Err rejects every retired IBC message. The types exist only so that
// transactions in old blocks decode for queries.
var Err = errors.New("ibc is retired: this message type only decodes historical transactions")

// Signers returns the address in a retired message's signer field, or nil
// when the field does not parse.
func Signers(addr string) []sdk.AccAddress {
	acc, err := sdk.AccAddressFromBech32(addr)
	if err != nil {
		return nil
	}
	return []sdk.AccAddress{acc}
}
