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
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
)

func requireInvalid(t *testing.T, err error) {
	t.Helper()
	require.Equal(t, codes.InvalidArgument, status.Code(err), err)
}

// The native keepers check a request before they route it to the contract, so a
// bad one is refused once and never reaches the contract.
func TestActiveKeepersRefuseEmptyRequests(t *testing.T) {
	v, ctx := &vm{}, sdk.WrapSDKContext(newContext())
	contract := NewContract(v, v)

	slashing := slashingkeeper.NewKeeper(nil, nil, nil, nil, "")
	slashing.RouteToContract(server{contract, ""})
	_, err := slashing.Params(ctx, nil)
	requireInvalid(t, err)
	_, err = slashing.SigningInfo(ctx, nil)
	requireInvalid(t, err)
	_, err = slashing.SigningInfo(ctx, &slashingtypes.QuerySigningInfoRequest{})
	requireInvalid(t, err)
	_, err = slashing.SigningInfos(ctx, nil)
	requireInvalid(t, err)

	evidence := evidencekeeper.NewKeeper(nil, nil, nil, nil)
	evidence.RouteToContract(evidenceServer{contract})
	_, err = evidence.Evidence(ctx, nil)
	requireInvalid(t, err)
	_, err = evidence.Evidence(ctx, &evidencetypes.QueryEvidenceRequest{})
	requireInvalid(t, err)
	_, err = evidence.AllEvidence(ctx, nil)
	requireInvalid(t, err)

	require.Empty(t, v.sent)
}

func TestEvidenceKeeperReadsContractOnceActive(t *testing.T) {
	v, ctx := &vm{answers: map[string]json.RawMessage{
		"all_evidence": json.RawMessage(`[]`),
		"evidence":     json.RawMessage(`null`),
	}}, sdk.WrapSDKContext(newContext())
	keeper := evidencekeeper.NewKeeper(nil, nil, nil, nil)
	keeper.RouteToContract(evidenceServer{NewContract(v, v)})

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
