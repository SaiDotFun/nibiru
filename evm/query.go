// Copyright (c) 2023-2024 Nibi, Inc.
package evm

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/x/nutil"
)

func (m QueryTraceTxRequest) UnpackInterfaces(unpacker codectypes.AnyUnpacker) error {
	if err := unpackTraceMsgs(unpacker, m.Predecessors...); err != nil {
		return err
	}
	return unpackTraceMsgs(unpacker, m.Msg)
}

func (m QueryTraceBlockRequest) UnpackInterfaces(unpacker codectypes.AnyUnpacker) error {
	return unpackTraceMsgs(unpacker, m.Txs...)
}

// unpackTraceMsgs skips missing messages. Validate rejects them with a status
// code that gRPC would replace if decoding failed here.
func unpackTraceMsgs(unpacker codectypes.AnyUnpacker, msgs ...*MsgEthereumTx) error {
	for _, msg := range msgs {
		if msg == nil {
			continue
		}
		if err := msg.UnpackInterfaces(unpacker); err != nil {
			return err
		}
	}
	return nil
}

func validateTraceMsgs(msgs ...*MsgEthereumTx) error {
	for _, msg := range msgs {
		if msg == nil {
			return status.Error(codes.InvalidArgument, "missing transaction message")
		}
		if _, err := UnpackTxData(msg.Data); err != nil {
			return status.Errorf(codes.InvalidArgument, "transaction message: %s", err)
		}
	}
	return nil
}

func (req *QueryEthAccountRequest) Validate() (addrBech32 sdk.AccAddress, err error) {
	if req == nil {
		err = nutil.ErrNilGrpcMsg
		return
	}
	addrBech32, err = eth.NibiruAddrFromStr(req.Address)
	return addrBech32, err
}

func (req *QueryValidatorAccountRequest) Validate() (
	consAddr sdk.ConsAddress, err error,
) {
	if req == nil {
		return consAddr, status.Error(codes.InvalidArgument, "empty request")
	}

	consAddr, err = sdk.ConsAddressFromBech32(req.ConsAddress)
	if err != nil {
		return consAddr, status.Error(
			codes.InvalidArgument, err.Error(),
		)
	}
	return consAddr, nil
}

func (req *QueryBalanceRequest) Validate() (addrBech32 sdk.AccAddress, err error) {
	if req == nil {
		err = nutil.ErrNilGrpcMsg
		return
	}
	addrBech32, err = eth.NibiruAddrFromStr(req.Address)
	return addrBech32, err
}

func (req *QueryStorageRequest) Validate() error {
	if req == nil {
		return nutil.ErrNilGrpcMsg
	}
	if err := eth.ValidateAddress(req.Address); err != nil {
		return status.Error(
			codes.InvalidArgument,
			ErrZeroAddress.Error(),
		)
	}
	return nil
}

func (req *QueryCodeRequest) Validate() error {
	if req == nil {
		return nutil.ErrNilGrpcMsg
	}

	if err := eth.ValidateAddress(req.Address); err != nil {
		return status.Error(
			codes.InvalidArgument,
			ErrZeroAddress.Error(),
		)
	}
	return nil
}

func (req *EthCallRequest) Validate() error {
	if req == nil {
		return nutil.ErrNilGrpcMsg
	}
	return nil
}

func (req *QueryTraceTxRequest) Validate() error {
	if req == nil {
		return nutil.ErrNilGrpcMsg
	}

	if req.TraceConfig != nil && req.TraceConfig.Limit < 0 {
		return status.Errorf(codes.InvalidArgument, "output limit cannot be negative, got %d", req.TraceConfig.Limit)
	}
	if err := validateTraceMsgs(req.Msg); err != nil {
		return err
	}
	return validateTraceMsgs(req.Predecessors...)
}

func (req *QueryTraceBlockRequest) Validate() error {
	if req == nil {
		return nutil.ErrNilGrpcMsg
	}

	if req.TraceConfig != nil && req.TraceConfig.Limit < 0 {
		return status.Errorf(codes.InvalidArgument, "output limit cannot be negative, got %d", req.TraceConfig.Limit)
	}
	return validateTraceMsgs(req.Txs...)
}
