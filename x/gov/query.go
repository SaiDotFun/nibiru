package gov

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	v1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// queryServer answers from the contract's records when it is active.
type queryServer struct{ k Keeper }

// NewQueryServer returns the gov v1 query server.
func NewQueryServer(k Keeper) v1.QueryServer { return queryServer{k} }

// open returns the contract's state, or nil while the native module is active.
func (q queryServer) open(goCtx context.Context) storetypes.KVStore {
	ctx := sdk.UnwrapSDKContext(goCtx)
	addr, active := q.k.contractAddr(ctx)
	if !active {
		return nil
	}
	return q.k.state(ctx, addr)
}

func loadProposal(store storetypes.KVStore, id uint64) (*v1.Proposal, error) {
	if id == 0 {
		return nil, status.Error(codes.InvalidArgument, "proposal id can not be 0")
	}
	record, found, err := load[proposalRecord](store, mapping.MapKey("proposals", mapping.U64Key(id)))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !found {
		return nil, status.Errorf(codes.NotFound, "proposal %d doesn't exist", id)
	}
	return withMessages(store, record)
}

func withMessages(store storetypes.KVStore, record proposalRecord) (*v1.Proposal, error) {
	proposal, err := record.sdk()
	if err != nil {
		return nil, err
	}
	stored, err := proposalAnys(store, record.ID)
	if err != nil {
		return nil, err
	}
	proposal.Messages = stored.Messages
	return proposal, nil
}

func (q queryServer) Proposal(goCtx context.Context, req *v1.QueryProposalRequest) (*v1.QueryProposalResponse, error) {
	store := q.open(goCtx)
	if store == nil || req == nil {
		return q.k.native.Proposal(goCtx, req)
	}
	proposal, err := loadProposal(store, req.ProposalId)
	if err != nil {
		return nil, err
	}
	return &v1.QueryProposalResponse{Proposal: proposal}, nil
}

func (q queryServer) Proposals(goCtx context.Context, req *v1.QueryProposalsRequest) (*v1.QueryProposalsResponse, error) {
	store := q.open(goCtx)
	if store == nil || req == nil {
		return q.k.native.Proposals(goCtx, req)
	}
	for _, address := range []string{req.Voter, req.Depositor} {
		if address != "" {
			if _, err := sdk.AccAddressFromBech32(address); err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
		}
	}
	proposals := []*v1.Proposal{}
	page, err := query.FilteredPaginate(prefix.NewStore(store, proposalsPrefix), req.Pagination,
		func(key, value []byte, accumulate bool) (bool, error) {
			id := binary.BigEndian.Uint64(key)
			var record proposalRecord
			if err := json.Unmarshal(value, &record); err != nil {
				return false, err
			}
			if v1.ValidProposalStatus(req.ProposalStatus) && record.Status != statusNames[req.ProposalStatus] ||
				req.Voter != "" && !store.Has(append(votesPrefix(id), req.Voter...)) ||
				req.Depositor != "" && !store.Has(append(depositsPrefix(id), req.Depositor...)) {
				return false, nil
			}
			if accumulate {
				proposal, err := withMessages(store, record)
				if err != nil {
					return false, err
				}
				proposals = append(proposals, proposal)
			}
			return true, nil
		})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &v1.QueryProposalsResponse{Proposals: proposals, Pagination: page}, nil
}

// checkRecord validates the arguments that vote and deposit lookups share.
func checkRecord(id uint64, role, address string) error {
	if id == 0 {
		return status.Error(codes.InvalidArgument, "proposal id can not be 0")
	}
	if address == "" {
		return status.Errorf(codes.InvalidArgument, "empty %s address", role)
	}
	_, err := sdk.AccAddressFromBech32(address)
	return err
}

func (q queryServer) Vote(goCtx context.Context, req *v1.QueryVoteRequest) (*v1.QueryVoteResponse, error) {
	store := q.open(goCtx)
	if store == nil || req == nil {
		return q.k.native.Vote(goCtx, req)
	}
	if err := checkRecord(req.ProposalId, "voter", req.Voter); err != nil {
		return nil, err
	}
	record, found, err := load[voteRecord](store, append(votesPrefix(req.ProposalId), req.Voter...))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !found {
		return nil, status.Errorf(codes.InvalidArgument,
			"voter: %v not found for proposal: %v", req.Voter, req.ProposalId)
	}
	vote, err := record.sdk(req.ProposalId, req.Voter)
	return &v1.QueryVoteResponse{Vote: vote}, err
}

func (q queryServer) Votes(goCtx context.Context, req *v1.QueryVotesRequest) (*v1.QueryVotesResponse, error) {
	store := q.open(goCtx)
	if store == nil || req == nil || req.ProposalId == 0 {
		return q.k.native.Votes(goCtx, req)
	}
	var votes v1.Votes
	page, err := query.Paginate(prefix.NewStore(store, votesPrefix(req.ProposalId)), req.Pagination,
		func(voter, value []byte) error {
			var record voteRecord
			if err := json.Unmarshal(value, &record); err != nil {
				return err
			}
			vote, err := record.sdk(req.ProposalId, string(voter))
			votes = append(votes, vote)
			return err
		})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &v1.QueryVotesResponse{Votes: votes, Pagination: page}, nil
}

func (q queryServer) Params(goCtx context.Context, req *v1.QueryParamsRequest) (*v1.QueryParamsResponse, error) {
	store := q.open(goCtx)
	if store == nil || req == nil {
		return q.k.native.Params(goCtx, req)
	}
	record, _, err := load[paramsRecord](store, paramsKey)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	params := record.sdk()
	response := &v1.QueryParamsResponse{Params: &params}
	//nolint:staticcheck // Clients still request the deprecated parts.
	switch req.ParamsType {
	case v1.ParamDeposit:
		part := v1.NewDepositParams(params.MinDeposit, params.MaxDepositPeriod)
		response.DepositParams = &part
	case v1.ParamVoting:
		part := v1.NewVotingParams(params.VotingPeriod)
		response.VotingParams = &part
	case v1.ParamTallying:
		part := v1.NewTallyParams(params.Quorum, params.Threshold, params.VetoThreshold)
		response.TallyParams = &part
	default:
		return nil, status.Errorf(codes.InvalidArgument, "%s is not a valid parameter type", req.ParamsType)
	}
	return response, nil
}

func (q queryServer) Deposit(goCtx context.Context, req *v1.QueryDepositRequest) (*v1.QueryDepositResponse, error) {
	store := q.open(goCtx)
	if store == nil || req == nil {
		return q.k.native.Deposit(goCtx, req)
	}
	if err := checkRecord(req.ProposalId, "depositor", req.Depositor); err != nil {
		return nil, err
	}
	amount, found, err := load[sdk.Coins](store, append(depositsPrefix(req.ProposalId), req.Depositor...))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !found {
		return nil, status.Errorf(codes.InvalidArgument,
			"depositer: %v not found for proposal: %v", req.Depositor, req.ProposalId)
	}
	return &v1.QueryDepositResponse{Deposit: &v1.Deposit{
		ProposalId: req.ProposalId, Depositor: req.Depositor, Amount: amount,
	}}, nil
}

func (q queryServer) Deposits(goCtx context.Context, req *v1.QueryDepositsRequest) (*v1.QueryDepositsResponse, error) {
	store := q.open(goCtx)
	if store == nil || req == nil || req.ProposalId == 0 {
		return q.k.native.Deposits(goCtx, req)
	}
	var deposits []*v1.Deposit
	page, err := query.Paginate(prefix.NewStore(store, depositsPrefix(req.ProposalId)), req.Pagination,
		func(depositor, value []byte) error {
			var amount sdk.Coins
			if err := json.Unmarshal(value, &amount); err != nil {
				return err
			}
			deposits = append(deposits, &v1.Deposit{
				ProposalId: req.ProposalId, Depositor: string(depositor), Amount: amount,
			})
			return nil
		})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &v1.QueryDepositsResponse{Deposits: deposits, Pagination: page}, nil
}

func (q queryServer) TallyResult(goCtx context.Context, req *v1.QueryTallyResultRequest) (*v1.QueryTallyResultResponse, error) {
	store := q.open(goCtx)
	if store == nil || req == nil {
		return q.k.native.TallyResult(goCtx, req)
	}
	proposal, err := loadProposal(store, req.ProposalId)
	if err != nil {
		return nil, err
	}
	if proposal.Status != v1.StatusVotingPeriod {
		return &v1.QueryTallyResultResponse{Tally: proposal.FinalTallyResult}, nil
	}
	ctx := sdk.UnwrapSDKContext(goCtx)
	// Before the first block after a restart the query header has no time, but
	// Wasm requires one. The tally does not read it.
	if ctx.BlockTime().IsZero() {
		ctx = ctx.WithBlockTime(time.Unix(0, 1).UTC())
	}
	request, err := json.Marshal(map[string]any{
		"tally_result": map[string]any{"proposal_id": req.ProposalId},
	})
	if err != nil {
		return nil, err
	}
	addr, _ := q.k.contractAddr(ctx)
	// The tally reads the staking contract, so it needs a query with callbacks.
	data, err := q.k.wasm.QuerySmart(ctx, addr, request)
	if err != nil {
		return nil, err
	}
	var tally tallyRecord
	if err := json.Unmarshal(data, &tally); err != nil {
		return nil, err
	}
	return &v1.QueryTallyResultResponse{Tally: tally.sdk()}, nil
}
