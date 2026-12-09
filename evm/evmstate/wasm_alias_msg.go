package evmstate

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"

	"github.com/NibiruChain/nibiru/v2/evm"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func (k *Keeper) RegisterWasmAlias(ctx context.Context, msg *evm.MsgRegisterWasmAlias) (*evm.MsgRegisterWasmAliasResponse, error) {
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}
	alias, err := k.BindWasmAlias(sdk.UnwrapSDKContext(ctx), sdk.MustAccAddressFromBech32(msg.WasmAddress))
	if err != nil {
		return nil, err
	}
	if alias == (common.Address{}) {
		return nil, ErrWasmAliasNotRegistered
	}
	return &evm.MsgRegisterWasmAliasResponse{Alias: alias.Hex()}, nil
}

func (k *Keeper) TransferWasmAliasERC20(ctx context.Context, msg *evm.MsgTransferWasmAliasERC20) (*evm.MsgTransferWasmAliasERC20Response, error) {
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}
	if err := k.callAliasERC20(sdk.UnwrapSDKContext(ctx), "transfer", msg.Sender, msg.Token, msg.Recipient, msg.Amount); err != nil {
		return nil, err
	}
	return &evm.MsgTransferWasmAliasERC20Response{}, nil
}

func (k *Keeper) ApproveWasmAliasERC20(ctx context.Context, msg *evm.MsgApproveWasmAliasERC20) (*evm.MsgApproveWasmAliasERC20Response, error) {
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}
	if err := k.callAliasERC20(sdk.UnwrapSDKContext(ctx), "approve", msg.Sender, msg.Token, msg.Spender, msg.Amount); err != nil {
		return nil, err
	}
	return &evm.MsgApproveWasmAliasERC20Response{}, nil
}

func (k *Keeper) callAliasERC20(ctx sdk.Context, method, sender, token, destination, amount string) error {
	from, err := k.ResolveEVMRecipient(ctx, sdk.MustAccAddressFromBech32(sender))
	if err != nil {
		return err
	}
	address, err := evm.ParseRecipient(destination)
	if err != nil {
		return err
	}
	recipient, err := k.ResolveEVMRecipient(ctx, address)
	if err != nil {
		return err
	}

	tokenAddr := common.HexToAddress(token)
	ctx = ctx.WithValue(evm.CtxKeyVMSenderGuard, true)
	sdb := k.NewSDB(ctx, k.TxConfig(ctx, ctx.EvmTxHash()))
	if sdb.GetCodeSize(tokenAddr) == 0 {
		return fmt.Errorf("ERC-20 target has no EVM code")
	}
	value, _ := new(big.Int).SetString(amount, 10)
	abi := k.ERC20().ABI
	input, err := abi.Pack(method, recipient, value)
	if err != nil {
		return err
	}
	evmObj := k.NewEVM(sdb.Ctx(), core.Message{From: from, To: &tokenAddr, GasPrice: big.NewInt(0)}, k.GetEVMConfig(sdb.Ctx()), nil, sdb)
	response, err := k.CallContract(evmObj, from, &tokenAddr, input,
		getCallGasLimit63_64(sdb.Ctx(), evm.Erc20GasLimitExecute), evm.COMMIT_READONLY, nil)
	if err != nil {
		return err
	}
	var result ERC20Bool
	if err := abi.UnpackIntoInterface(&result, method, response.Ret); err != nil {
		return err
	}
	if !result.Value {
		return fmt.Errorf("ERC-20 %s returned false", method)
	}
	sdb.Commit()
	return nil
}
