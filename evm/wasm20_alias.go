package evm

import (
	"fmt"
	"math/big"

	"github.com/NibiruChain/nibiru/v2/eth"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// ParseBech32Addr parses EVM hex or Nibiru Bech32 into a full SDK address.
func ParseBech32Addr(input string) (sdk.AccAddress, error) {
	if eth.ValidateAddress(input) == nil {
		addr, err := eth.NewEIP55AddrFromStr(input)
		return sdk.AccAddress(addr.Bytes()), err
	}
	address, err := sdk.AccAddressFromBech32(input)
	if err != nil || (len(address) != 20 && len(address) != 32) {
		return nil, fmt.Errorf("invalid EVM or Nibiru address")
	}
	return address, nil
}

func aliasMsgSigners(sender string) []sdk.AccAddress {
	return []sdk.AccAddress{sdk.MustAccAddressFromBech32(sender)}
}

func (m MsgRegisterWasm20Alias) GetSigners() []sdk.AccAddress { return aliasMsgSigners(m.Sender) }

func (m MsgRegisterWasm20Alias) ValidateBasic() error {
	if _, err := sdk.AccAddressFromBech32(m.Sender); err != nil {
		return err
	}
	address, err := sdk.AccAddressFromBech32(m.WasmAddr)
	if err != nil || len(address) != 32 {
		return fmt.Errorf("invalid Wasm contract address")
	}
	return nil
}

func (m MsgWasm20TransferERC20) GetSigners() []sdk.AccAddress { return aliasMsgSigners(m.Sender) }
func (m MsgWasm20ApproveERC20) GetSigners() []sdk.AccAddress  { return aliasMsgSigners(m.Sender) }

func (m MsgWasm20TransferERC20) ValidateBasic() error {
	return validateAliasERC20(m.Sender, m.Token, m.ToAddr, m.Amount)
}

func (m MsgWasm20ApproveERC20) ValidateBasic() error {
	return validateAliasERC20(m.Sender, m.Token, m.Spender, m.Amount)
}

func validateAliasERC20(sender, token, destination, amount string) error {
	address, err := sdk.AccAddressFromBech32(sender)
	if err != nil || len(address) != 32 {
		return fmt.Errorf("ERC-20 alias sender must be a Wasm contract")
	}
	if err := eth.ValidateAddress(token); err != nil {
		return err
	}
	if _, err := ParseBech32Addr(destination); err != nil {
		return err
	}
	integer, ok := new(big.Int).SetString(amount, 10)
	if !ok || integer.Sign() < 0 || integer.BitLen() > 256 {
		return fmt.Errorf("amount must be a uint256")
	}
	return nil
}
