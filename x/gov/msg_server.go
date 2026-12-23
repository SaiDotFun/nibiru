package gov

import (
	"context"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	govkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/keeper"
	v1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
)

// msgServer sends messages to the contract when it is active. The embedded
// native server also keeps ExecLegacyContent, whose handlers are Go code.
type msgServer struct {
	v1.MsgServer
	k Keeper
}

// NewMsgServer returns the gov v1 message server.
func NewMsgServer(k Keeper) v1.MsgServer {
	return msgServer{govkeeper.NewMsgServerImpl(k.native), k}
}

// run executes an action as the account that signed the protobuf message.
func (s msgServer) run(ctx sdk.Context, signer, action string, args any) error {
	sender, err := sdk.AccAddressFromBech32(signer)
	if err != nil {
		return err
	}
	return s.k.execute(ctx, sender, min(ctx.GasMeter().GasRemaining(), callGasCap), action, args)
}

type anyJSON struct {
	TypeURL string `json:"type_url"`
	Value   []byte `json:"value"`
}

func (s msgServer) SubmitProposal(goCtx context.Context, msg *v1.MsgSubmitProposal) (*v1.MsgSubmitProposalResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	addr, active := s.k.contractAddr(ctx)
	if !active {
		return s.MsgServer.SubmitProposal(goCtx, msg)
	}
	id, _, err := load[uint64](s.k.state(ctx, addr), nextProposalIDKey)
	if err != nil {
		return nil, err
	}
	messages := make([]anyJSON, len(msg.Messages))
	for i, m := range msg.Messages {
		messages[i] = anyJSON{m.TypeUrl, append([]byte{}, m.Value...)}
	}
	err = s.run(ctx, msg.Proposer, "submit_proposal", map[string]any{
		"messages":        messages,
		"initial_deposit": sdk.Coins(msg.InitialDeposit),
		"metadata":        msg.Metadata,
		"title":           msg.Title,
		"summary":         msg.Summary,
	})
	if err != nil {
		return nil, err
	}
	return &v1.MsgSubmitProposalResponse{ProposalId: id}, nil
}

func (s msgServer) Deposit(goCtx context.Context, msg *v1.MsgDeposit) (*v1.MsgDepositResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, active := s.k.contractAddr(ctx); !active {
		return s.MsgServer.Deposit(goCtx, msg)
	}
	err := s.run(ctx, msg.Depositor, "deposit", map[string]any{
		"proposal_id": msg.ProposalId,
		"amount":      sdk.Coins(msg.Amount),
	})
	if err != nil {
		return nil, err
	}
	return &v1.MsgDepositResponse{}, nil
}

func (s msgServer) Vote(goCtx context.Context, msg *v1.MsgVote) (*v1.MsgVoteResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, active := s.k.contractAddr(ctx); !active {
		return s.MsgServer.Vote(goCtx, msg)
	}
	err := s.vote(ctx, msg.Voter, msg.ProposalId, v1.NewNonSplitVoteOption(msg.Option), msg.Metadata)
	if err != nil {
		return nil, err
	}
	return &v1.MsgVoteResponse{}, nil
}

func (s msgServer) VoteWeighted(goCtx context.Context, msg *v1.MsgVoteWeighted) (*v1.MsgVoteWeightedResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, active := s.k.contractAddr(ctx); !active {
		return s.MsgServer.VoteWeighted(goCtx, msg)
	}
	if err := s.vote(ctx, msg.Voter, msg.ProposalId, msg.Options, msg.Metadata); err != nil {
		return nil, err
	}
	return &v1.MsgVoteWeightedResponse{}, nil
}

func (s msgServer) vote(ctx sdk.Context, voter string, id uint64, options v1.WeightedVoteOptions, metadata string) error {
	record, err := newVoteRecord(options, metadata)
	if err != nil {
		return err
	}
	return s.run(ctx, voter, "vote", map[string]any{
		"proposal_id": id,
		"options":     record.Options,
		"metadata":    record.Metadata,
	})
}

func (s msgServer) UpdateParams(goCtx context.Context, msg *v1.MsgUpdateParams) (*v1.MsgUpdateParamsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, active := s.k.contractAddr(ctx); !active {
		return s.MsgServer.UpdateParams(goCtx, msg)
	}
	err := s.run(ctx, msg.Authority, "update_params", map[string]any{"params": newParamsRecord(msg.Params)})
	if err != nil {
		return nil, err
	}
	return &v1.MsgUpdateParamsResponse{}, nil
}
