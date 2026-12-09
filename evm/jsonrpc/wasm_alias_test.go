package jsonrpc_test

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"
	"strconv"

	"github.com/cosmos/gogoproto/proto"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm"
	evmcli "github.com/NibiruChain/nibiru/v2/evm/cli"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/tx"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/localnet"
	wasmtestdata "github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func (s *BackendSuite) TestWasmAliasHappyPath() {
	testMutex.Lock()
	defer testMutex.Unlock()

	ctx := context.Background()
	validator := s.cli.FromAddr.String()
	queryClient := evm.NewQueryClient(s.cli.ClientCtx)
	params, err := queryClient.Params(ctx, &evm.QueryParamsRequest{})
	s.Require().NoError(err)

	native := evm.NativeToWei(big.NewInt(1))
	recipient := common.HexToAddress("0x356e97eabb24139b6b09f911fa5e005d3fc0fa04")
	probe := ethereum.CallMsg{From: s.evmSenderEthAddr, To: &recipient, Value: native}
	gasBefore, err := s.cli.EvmRpcClient.EstimateGas(ctx, probe)
	s.Require().NoError(err)

	plugins, _, err := evm.WasmPluginAddrsByName(params.Params.WasmPlugins)
	s.Require().NoError(err)
	if plugins[evm.WasmPluginNameAliasRegistry] == nil {
		var namespace [32]byte
		s.ethChainID.FillBytes(namespace[:])
		registry := s.instantiateAliasTestContract(evmtest.WasmAliasRegistryFixture,
			fmt.Sprintf(`{"namespace":"%s"}`, hex.EncodeToString(namespace[:])))
		params.Params.WasmPlugins = append(params.Params.WasmPlugins, evm.WasmPlugin{
			Name: evm.WasmPluginNameAliasRegistry, Addr: registry,
		})
		s.broadcastAliasTestMsg(&evm.MsgUpdateParams{Authority: validator, Params: params.Params})
	}

	gasAfter, err := s.cli.EvmRpcClient.EstimateGas(ctx, probe)
	s.Require().NoError(err)
	s.T().Logf("ordinary EVM transfer estimate before and after registry setup: %d / %d gas", gasBefore, gasAfter)

	contract := s.instantiateAliasTestContract(wasmtestdata.ReflectContractWasm, "{}")
	forward, err := queryClient.EthAccount(ctx, &evm.QueryEthAccountRequest{Address: contract})
	s.Require().NoError(err)
	s.Require().True(common.IsHexAddress(forward.EthAddress))
	reverse, err := queryClient.EthAccount(ctx, &evm.QueryEthAccountRequest{Address: forward.EthAddress})
	s.Require().NoError(err)
	s.Require().Equal(contract, reverse.Bech32Address)
	alias := common.HexToAddress(forward.EthAddress)

	hash := s.SendNibiViaEthTransfer(alias, native, false)
	_, _, receipt, _ := WaitForReceipt(s, hash)
	s.Require().NotNil(receipt)
	s.Require().Equal(gethtypes.ReceiptStatusSuccessful, receipt.Status)
	nativeBalance, err := queryClient.Balance(ctx, &evm.QueryBalanceRequest{Address: contract})
	s.Require().NoError(err)
	s.Require().Equal(native.String(), nativeBalance.BalanceWei)

	// Fund the Wasm contract with WNIBI through the public Cosmos CLI.
	wrapped := params.Params.CanonicalWnibi
	_, err = s.cli.ExecTxCmd(evmcli.CmdConvertCoinToEvm(), []string{contract, "3unibi"}, localnet.WithTxGas("auto"))
	s.Require().NoError(err)
	balance, err := queryClient.Balance(ctx, &evm.QueryBalanceRequest{Address: contract, Token: wrapped.Hex()})
	s.Require().NoError(err)
	s.Require().Equal(evm.NativeToWei(big.NewInt(3)).String(), balance.Erc20.BalanceBase)

	execute := func(msg sdk.Msg) {
		binary, err := proto.Marshal(msg)
		s.Require().NoError(err)
		msgJSON := fmt.Sprintf(`{"reflect_msg":{"msgs":[{"stargate":{"type_url":"%s","value":"%s"}}]}}`,
			sdk.MsgTypeURL(msg), base64.StdEncoding.EncodeToString(binary))
		s.broadcastAliasTestMsg(&wasmtypes.MsgExecuteContract{
			Sender: validator, Contract: contract, Msg: wasmtypes.RawContractMessage(msgJSON),
		})
	}
	execute(&evm.MsgApproveWasmAliasERC20{
		Sender: contract, Token: wrapped.Hex(), Spender: recipient.Hex(), Amount: native.String(),
	})
	allowanceCall, err := embeds.SmartContract_WNIBI.ABI.Pack("allowance", alias, recipient)
	s.Require().NoError(err)
	allowance, err := s.cli.EvmRpcClient.CallContract(ctx, ethereum.CallMsg{To: &wrapped.Address, Data: allowanceCall}, nil)
	s.Require().NoError(err)
	s.Require().Equal(native.String(), new(big.Int).SetBytes(allowance).String())

	before, err := queryClient.Balance(ctx, &evm.QueryBalanceRequest{Address: recipient.Hex(), Token: wrapped.Hex()})
	s.Require().NoError(err)
	execute(&evm.MsgTransferWasmAliasERC20{
		Sender: contract, Token: wrapped.Hex(), Recipient: recipient.Hex(), Amount: native.String(),
	})
	after, err := queryClient.Balance(ctx, &evm.QueryBalanceRequest{Address: recipient.Hex(), Token: wrapped.Hex()})
	s.Require().NoError(err)
	beforeWei, _ := new(big.Int).SetString(before.Erc20.BalanceBase, 10)
	afterWei, _ := new(big.Int).SetString(after.Erc20.BalanceBase, 10)
	s.Require().Equal(native.String(), new(big.Int).Sub(afterWei, beforeWei).String())

	roundTripAmount, ok := sdk.NewIntFromString(native.String())
	s.Require().True(ok)
	execute(&evm.MsgConvertEvmToCoin{Sender: contract, Erc20Addr: eth.EIP55Addr{Address: wrapped.Address}, Amount: roundTripAmount, ToAddr: contract})
	balance, err = queryClient.Balance(ctx, &evm.QueryBalanceRequest{Address: contract, Token: wrapped.Hex()})
	s.Require().NoError(err)
	s.Require().Equal(native.String(), balance.Erc20.BalanceBase)
	s.Require().Equal(new(big.Int).Mul(native, big.NewInt(2)).String(), balance.BalanceWei)

	execute(&banktypes.MsgSend{
		FromAddress: contract, ToAddress: eth.EthAddrToNibiruAddr(recipient).String(),
		Amount: sdk.NewCoins(sdk.NewInt64Coin("unibi", 1)),
	})
	remaining, err := s.cli.EvmRpcClient.BalanceAt(ctx, alias, nil)
	s.Require().NoError(err)
	s.Require().Equal(native.String(), remaining.String())
}

func (s *BackendSuite) broadcastAliasTestMsg(msg sdk.Msg) *sdk.TxResponse {
	cmd := &cobra.Command{
		Use: "broadcast",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, err := client.GetClientTxContext(cmd)
			if err != nil {
				return err
			}
			return tx.GenerateOrBroadcastTxCLI(ctx, cmd.Flags(), msg)
		},
	}
	flags.AddTxFlagsToCmd(cmd)
	response, err := s.cli.ExecTxCmd(cmd, nil, localnet.WithTxGas("auto"))
	s.Require().NoError(err)
	return response
}

func (s *BackendSuite) instantiateAliasTestContract(code []byte, message string) string {
	validator := s.cli.FromAddr.String()
	uploaded := s.broadcastAliasTestMsg(&wasmtypes.MsgStoreCode{Sender: validator, WASMByteCode: code})
	codeID, err := strconv.ParseUint(s.aliasTestEventAttribute(uploaded, "store_code", "code_id"), 10, 64)
	s.Require().NoError(err)
	instantiated := s.broadcastAliasTestMsg(&wasmtypes.MsgInstantiateContract{
		Sender: validator, CodeID: codeID, Label: "evm-alias-localnet", Msg: wasmtypes.RawContractMessage(message),
	})
	return s.aliasTestEventAttribute(instantiated, "instantiate", "_contract_address")
}

func (s *BackendSuite) aliasTestEventAttribute(response *sdk.TxResponse, kind, key string) string {
	for _, event := range response.Events {
		if event.Type != kind {
			continue
		}
		for _, attribute := range event.Attributes {
			if string(attribute.Key) == key {
				return string(attribute.Value)
			}
		}
	}
	s.T().Fatalf("missing %s.%s on %s: %v", kind, key, response.TxHash, response.Events)
	return ""
}
