package types

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// The native oracle module is retired. Its messages stay registered only so
// past transactions decode; ValidateBasic rejects any new one.
var (
	_ sdk.Msg = &MsgAggregateExchangeRatePrevote{}
	_ sdk.Msg = &MsgAggregateExchangeRateVote{}
	_ sdk.Msg = &MsgDelegateFeedConsent{}
	_ sdk.Msg = &MsgEditOracleParams{}
)

func (MsgAggregateExchangeRatePrevote) ValidateBasic() error { return ErrOracleRetired }
func (MsgAggregateExchangeRateVote) ValidateBasic() error    { return ErrOracleRetired }
func (MsgDelegateFeedConsent) ValidateBasic() error          { return ErrOracleRetired }
func (MsgEditOracleParams) ValidateBasic() error             { return ErrOracleRetired }

func (m MsgAggregateExchangeRatePrevote) GetSigners() []sdk.AccAddress {
	return signers(m.Feeder)
}

func (m MsgAggregateExchangeRateVote) GetSigners() []sdk.AccAddress {
	return signers(m.Feeder)
}

func (m MsgDelegateFeedConsent) GetSigners() []sdk.AccAddress {
	operator, _ := sdk.ValAddressFromBech32(m.Operator)
	return []sdk.AccAddress{sdk.AccAddress(operator)}
}

func (m MsgEditOracleParams) GetSigners() []sdk.AccAddress {
	return signers(m.Sender)
}

func signers(bech32 string) []sdk.AccAddress {
	addr, _ := sdk.AccAddressFromBech32(bech32)
	return []sdk.AccAddress{addr}
}
