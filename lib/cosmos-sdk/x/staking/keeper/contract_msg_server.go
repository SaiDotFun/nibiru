package keeper

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	cryptotypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

// contractMsgServer answers with the contract once it is registered, and with
// the native module until then.
type contractMsgServer struct{ native msgServer }

var _ types.MsgServer = contractMsgServer{}

// forward runs msg as the bech32 account signer.
func (s contractMsgServer) forward(ctx sdk.Context, contract sdk.AccAddress, signer string, msg obj) ([]byte, error) {
	account, err := sdk.AccAddressFromBech32(signer)
	if err != nil {
		return nil, err
	}
	return s.native.callContract(ctx, contract, account, msg)
}

func (s contractMsgServer) CreateValidator(goCtx context.Context, msg *types.MsgCreateValidator) (*types.MsgCreateValidatorResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	contract, active := s.native.contractAddr(ctx)
	if !active {
		return s.native.CreateValidator(goCtx, msg)
	}
	operator, err := sdk.ValAddressFromBech32(msg.ValidatorAddress)
	if err != nil {
		return nil, err
	}
	// ValidateBasic requires the delegator to be the operator's own account.
	if delegator, err := sdk.AccAddressFromBech32(msg.DelegatorAddress); err != nil {
		return nil, err
	} else if !delegator.Equals(sdk.AccAddress(operator)) {
		return nil, sdkerrors.ErrInvalidRequest.Wrap("validator address is invalid")
	}
	pubkey, err := consensusKey(ctx, msg)
	if err != nil {
		return nil, err
	}
	_, err = s.native.callContract(ctx, contract, sdk.AccAddress(operator), obj{"create_validator": obj{
		"description": contractDescription(msg.Description),
		"commission": obj{
			"rate":            msg.Commission.Rate.String(),
			"max_rate":        msg.Commission.MaxRate.String(),
			"max_change_rate": msg.Commission.MaxChangeRate.String(),
		},
		"min_self_delegation": msg.MinSelfDelegation.String(),
		"pubkey":              pubkey,
		"value":               newContractCoin(msg.Value),
	}})
	if err != nil {
		return nil, err
	}
	return &types.MsgCreateValidatorResponse{}, nil
}

// consensusKey returns the raw ed25519 key. The contract does not know the
// consensus parameters, so the check of allowed key types stays here.
func consensusKey(ctx sdk.Context, msg *types.MsgCreateValidator) ([]byte, error) {
	key, ok := msg.Pubkey.GetCachedValue().(cryptotypes.PubKey)
	if !ok {
		return nil, sdkerrors.ErrInvalidType.Wrapf("Expecting cryptotypes.PubKey, got %T", key)
	}
	allowed := []string{cmttypes.ABCIPubKeyTypeEd25519}
	if params := ctx.ConsensusParams(); params != nil && params.Validator != nil {
		allowed = params.Validator.PubKeyTypes
	}
	if _, isEd25519 := key.(*ed25519.PubKey); !isEd25519 || !slices.Contains(allowed, key.Type()) {
		return nil, types.ErrValidatorPubKeyTypeNotSupported.Wrapf("got: %s, expected: %s", key.Type(), allowed)
	}
	return key.Bytes(), nil
}

// contractDescription writes every field, because the generated JSON drops
// empty ones.
func contractDescription(d types.Description) obj {
	return obj{
		"moniker": d.Moniker, "identity": d.Identity, "website": d.Website,
		"security_contact": d.SecurityContact, "details": d.Details,
	}
}

func (s contractMsgServer) EditValidator(goCtx context.Context, msg *types.MsgEditValidator) (*types.MsgEditValidatorResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	contract, active := s.native.contractAddr(ctx)
	if !active {
		return s.native.EditValidator(goCtx, msg)
	}
	operator, err := sdk.ValAddressFromBech32(msg.ValidatorAddress)
	if err != nil {
		return nil, err
	}
	edit := obj{
		"description":         contractDescription(msg.Description),
		"commission_rate":     nil,
		"min_self_delegation": nil,
	}
	if msg.CommissionRate != nil {
		edit["commission_rate"] = msg.CommissionRate.String()
	}
	if msg.MinSelfDelegation != nil {
		edit["min_self_delegation"] = msg.MinSelfDelegation.String()
	}
	if _, err := s.native.callContract(ctx, contract, sdk.AccAddress(operator), obj{"edit_validator": edit}); err != nil {
		return nil, err
	}
	return &types.MsgEditValidatorResponse{}, nil
}

func (s contractMsgServer) Delegate(goCtx context.Context, msg *types.MsgDelegate) (*types.MsgDelegateResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	contract, active := s.native.contractAddr(ctx)
	if !active {
		return s.native.Delegate(goCtx, msg)
	}
	if _, err := s.forward(ctx, contract, msg.DelegatorAddress, obj{"delegate": obj{
		"validator": msg.ValidatorAddress, "amount": newContractCoin(msg.Amount),
	}}); err != nil {
		return nil, err
	}
	return &types.MsgDelegateResponse{}, nil
}

func (s contractMsgServer) BeginRedelegate(goCtx context.Context, msg *types.MsgBeginRedelegate) (*types.MsgBeginRedelegateResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	contract, active := s.native.contractAddr(ctx)
	if !active {
		return s.native.BeginRedelegate(goCtx, msg)
	}
	data, err := s.forward(ctx, contract, msg.DelegatorAddress, obj{"begin_redelegate": obj{
		"validator_src": msg.ValidatorSrcAddress, "validator_dst": msg.ValidatorDstAddress,
		"amount": newContractCoin(msg.Amount),
	}})
	if err != nil {
		return nil, err
	}
	done, err := completionTime(data)
	return &types.MsgBeginRedelegateResponse{CompletionTime: done}, err
}

func (s contractMsgServer) Undelegate(goCtx context.Context, msg *types.MsgUndelegate) (*types.MsgUndelegateResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	contract, active := s.native.contractAddr(ctx)
	if !active {
		return s.native.Undelegate(goCtx, msg)
	}
	data, err := s.forward(ctx, contract, msg.DelegatorAddress, obj{"undelegate": obj{
		"validator": msg.ValidatorAddress, "amount": newContractCoin(msg.Amount),
	}})
	if err != nil {
		return nil, err
	}
	done, err := completionTime(data)
	return &types.MsgUndelegateResponse{CompletionTime: done}, err
}

func (s contractMsgServer) CancelUnbondingDelegation(goCtx context.Context, msg *types.MsgCancelUnbondingDelegation) (*types.MsgCancelUnbondingDelegationResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	contract, active := s.native.contractAddr(ctx)
	if !active {
		return s.native.CancelUnbondingDelegation(goCtx, msg)
	}
	if _, err := s.forward(ctx, contract, msg.DelegatorAddress, obj{"cancel_unbonding_delegation": obj{
		"validator": msg.ValidatorAddress, "amount": newContractCoin(msg.Amount),
		"creation_height": msg.CreationHeight,
	}}); err != nil {
		// The module reports this one failure as a gRPC status.
		missing := fmt.Sprintf("unbonding delegation with delegator %s not found for validator %s",
			msg.DelegatorAddress, msg.ValidatorAddress)
		if strings.Contains(err.Error(), missing) {
			return nil, status.Error(codes.NotFound, missing)
		}
		return nil, err
	}
	return &types.MsgCancelUnbondingDelegationResponse{}, nil
}

func (s contractMsgServer) UpdateParams(goCtx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	contract, active := s.native.contractAddr(ctx)
	if !active {
		return s.native.UpdateParams(goCtx, msg)
	}
	if s.native.authority != msg.Authority {
		return nil, sdkerrors.Wrapf(govtypes.ErrInvalidSigner, "invalid authority; expected %s, got %s", s.native.authority, msg.Authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	if _, err := s.native.callContract(ctx, contract, nil, obj{"update_params": obj{
		"unbonding_time":      strconv.FormatInt(int64(msg.Params.UnbondingTime), 10),
		"max_validators":      msg.Params.MaxValidators,
		"max_entries":         msg.Params.MaxEntries,
		"historical_entries":  msg.Params.HistoricalEntries,
		"bond_denom":          msg.Params.BondDenom,
		"min_commission_rate": msg.Params.MinCommissionRate.String(),
	}}); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, nil
}
