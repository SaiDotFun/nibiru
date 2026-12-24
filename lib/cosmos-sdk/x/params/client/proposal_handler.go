package client

import (
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/client/cli"
	govclient "github.com/NibiruChain/nibiru/v2/x/gov/client"
)

// ProposalHandler is the param change proposal handler.
var ProposalHandler = govclient.NewProposalHandler(cli.NewSubmitParamChangeProposalTxCmd)
