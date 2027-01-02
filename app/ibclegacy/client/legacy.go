package client

import (
	"fmt"

	proto "github.com/cosmos/gogoproto/proto"

	"github.com/NibiruChain/nibiru/v2/app/ibclegacy/internal/retired"
)

// RouterKey is the legacy governance route of IBC client proposals.
const RouterKey = "ibc"

func (h Height) String() string {
	return fmt.Sprintf("%d-%d", h.RevisionNumber, h.RevisionHeight)
}

func (p *ClientUpdateProposal) GetTitle() string       { return p.Title }
func (p *ClientUpdateProposal) GetDescription() string { return p.Description }
func (*ClientUpdateProposal) ProposalRoute() string    { return RouterKey }
func (*ClientUpdateProposal) ProposalType() string     { return "ClientUpdate" }
func (*ClientUpdateProposal) ValidateBasic() error     { return retired.Err }

func (p *UpgradeProposal) GetTitle() string       { return p.Title }
func (p *UpgradeProposal) GetDescription() string { return p.Description }
func (*UpgradeProposal) ProposalRoute() string    { return RouterKey }
func (*UpgradeProposal) ProposalType() string     { return "IBCUpgrade" }
func (*UpgradeProposal) ValidateBasic() error     { return retired.Err }
func (p *UpgradeProposal) String() string         { return proto.CompactTextString(p) }
