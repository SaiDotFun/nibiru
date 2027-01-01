package authz

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DisabledServer preserves the disabled message routes and empty grant queries
// without requiring a module store.
type DisabledServer struct{}

func (DisabledServer) Grants(_ context.Context, req *QueryGrantsRequest) (*QueryGrantsResponse, error) {
	if req == nil {
		return nil, status.Errorf(codes.InvalidArgument, "empty request")
	}
	return &QueryGrantsResponse{}, nil
}

func (DisabledServer) GranterGrants(_ context.Context, req *QueryGranterGrantsRequest) (*QueryGranterGrantsResponse, error) {
	if req == nil {
		return nil, status.Errorf(codes.InvalidArgument, "empty request")
	}
	return &QueryGranterGrantsResponse{}, nil
}

func (DisabledServer) GranteeGrants(_ context.Context, req *QueryGranteeGrantsRequest) (*QueryGranteeGrantsResponse, error) {
	if req == nil {
		return nil, status.Errorf(codes.InvalidArgument, "empty request")
	}
	return &QueryGranteeGrantsResponse{}, nil
}

func (DisabledServer) Grant(context.Context, *MsgGrant) (*MsgGrantResponse, error) {
	return nil, ErrAuthzDisabled
}

func (DisabledServer) Revoke(context.Context, *MsgRevoke) (*MsgRevokeResponse, error) {
	return nil, ErrAuthzDisabled
}

func (DisabledServer) Exec(context.Context, *MsgExec) (*MsgExecResponse, error) {
	return nil, ErrAuthzDisabled
}
