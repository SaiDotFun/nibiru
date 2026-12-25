// Package simulation keeps the one hook x/08-wasm still calls. It goes with
// the 08-wasm module.
package simulation

import (
	"math/rand"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	simtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/simulation"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/simulation"
)

// ProposalMsgs returns a text proposal, which carries no messages.
func ProposalMsgs() []simtypes.WeightedProposalMsg {
	return []simtypes.WeightedProposalMsg{
		simulation.NewWeightedProposalMsg(
			"op_weight_submit_text_proposal", 5,
			func(*rand.Rand, sdk.Context, []simtypes.Account) sdk.Msg { return nil },
		),
	}
}
