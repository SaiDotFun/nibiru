package client

import (
	govclient "github.com/NibiruChain/nibiru/v2/x/gov/client"
	"github.com/NibiruChain/nibiru/v2/x/upgrade/client/cli"
)

var (
	LegacyProposalHandler       = govclient.NewProposalHandler(cli.NewCmdSubmitLegacyUpgradeProposal)
	LegacyCancelProposalHandler = govclient.NewProposalHandler(cli.NewCmdSubmitLegacyCancelUpgradeProposal)
)
