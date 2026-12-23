package slashing

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	evidencekeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/keeper"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
)

func requireInvalid(t *testing.T, err error) {
	t.Helper()
	require.Equal(t, codes.InvalidArgument, status.Code(err), err)
}

// With the contract active, the native keeper routes its queries to these
// servers, so bad requests must be answered here and not passed back.
func TestActiveServersRefuseEmptyRequests(t *testing.T) {
	v, n, ctx := &vm{}, &native{}, sdk.WrapSDKContext(newContext())
	server := NewServer(NewContract(v, v), "", n, n)

	_, err := server.Params(ctx, nil)
	requireInvalid(t, err)
	_, err = server.SigningInfo(ctx, nil)
	requireInvalid(t, err)
	_, err = server.SigningInfo(ctx, &slashingtypes.QuerySigningInfoRequest{})
	requireInvalid(t, err)
	_, err = server.SigningInfos(ctx, nil)
	requireInvalid(t, err)

	// The native keeper, routed to the contract as the app wires it.
	keeper := evidencekeeper.NewKeeper(nil, nil, nil, nil)
	keeper.RouteToContract(NewContract(v, v).Active, NewEvidenceServer(NewContract(v, v), keeper))
	_, err = keeper.Evidence(ctx, nil)
	requireInvalid(t, err)
	_, err = keeper.Evidence(ctx, &evidencetypes.QueryEvidenceRequest{})
	requireInvalid(t, err)
	_, err = keeper.AllEvidence(ctx, nil)
	requireInvalid(t, err)

	require.Zero(t, n.calls)
	require.Empty(t, v.sent)
}

func TestEvidenceKeeperReadsContractOnceActive(t *testing.T) {
	v, ctx := &vm{answers: map[string]json.RawMessage{
		"all_evidence": json.RawMessage(`[]`),
		"evidence":     json.RawMessage(`null`),
	}}, sdk.WrapSDKContext(newContext())
	keeper := evidencekeeper.NewKeeper(nil, nil, nil, nil)
	keeper.RouteToContract(NewContract(v, v).Active, NewEvidenceServer(NewContract(v, v), keeper))

	list, err := keeper.AllEvidence(ctx, &evidencetypes.QueryAllEvidenceRequest{})
	require.NoError(t, err)
	require.Empty(t, list.Evidence)
	_, err = keeper.Evidence(ctx, &evidencetypes.QueryEvidenceRequest{Hash: "00ff"})
	require.Equal(t, codes.NotFound, status.Code(err), err)

	// Inactive: the native keeper answers, here with its own request check.
	v.inactive = true
	_, err = keeper.Evidence(ctx, &evidencetypes.QueryEvidenceRequest{})
	require.ErrorContains(t, err, "hash is empty")
}
