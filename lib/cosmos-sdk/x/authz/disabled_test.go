package authz_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
)

func TestDisabledServerMessages(t *testing.T) {
	server := authz.DisabledServer{}
	ctx := context.Background()
	_, err := server.Grant(ctx, &authz.MsgGrant{})
	require.ErrorIs(t, err, authz.ErrAuthzDisabled)
	_, err = server.Revoke(ctx, &authz.MsgRevoke{})
	require.ErrorIs(t, err, authz.ErrAuthzDisabled)
	_, err = server.Exec(ctx, &authz.MsgExec{})
	require.ErrorIs(t, err, authz.ErrAuthzDisabled)
}

func TestGRPCQueriesReturnEmptyWhenAuthzDisabled(t *testing.T) {
	server := authz.DisabledServer{}
	ctx := context.Background()
	grants, err := server.Grants(ctx, &authz.QueryGrantsRequest{})
	require.NoError(t, err)
	require.Empty(t, grants.Grants)
	granter, err := server.GranterGrants(ctx, &authz.QueryGranterGrantsRequest{})
	require.NoError(t, err)
	require.Empty(t, granter.Grants)
	grantee, err := server.GranteeGrants(ctx, &authz.QueryGranteeGrantsRequest{})
	require.NoError(t, err)
	require.Empty(t, grantee.Grants)
}

func TestGRPCQueriesRejectNilRequests(t *testing.T) {
	server := authz.DisabledServer{}
	ctx := context.Background()
	_, err := server.Grants(ctx, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = server.GranterGrants(ctx, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = server.GranteeGrants(ctx, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
