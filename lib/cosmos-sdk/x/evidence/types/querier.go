package types

import (
	query "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
)

// NewQueryEvidenceRequest creates a new instance of QueryEvidenceRequest.
func NewQueryEvidenceRequest(hash string) *QueryEvidenceRequest {
	return &QueryEvidenceRequest{Hash: hash}
}

// NewQueryAllEvidenceRequest creates a new instance of QueryAllEvidenceRequest.
func NewQueryAllEvidenceRequest(pageReq *query.PageRequest) *QueryAllEvidenceRequest {
	return &QueryAllEvidenceRequest{Pagination: pageReq}
}

