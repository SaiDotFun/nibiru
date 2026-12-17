package node

import (
	"fmt"

	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// WithValidatorGuard supplies a chain-specific build check. An incompatible
// node can start as an observer, but consensus cannot use its signer.
func WithValidatorGuard(check func(chainID string) error) Option {
	return func(n *Node) { n.validatorGuard = check }
}

func (n *Node) guardValidator() error {
	if n.validatorGuard == nil {
		return nil
	}
	reason := n.validatorGuard(n.genesisDoc.ChainID)
	if reason == nil {
		return nil
	}
	pubKey, err := n.privValidator.GetPubKey()
	if err != nil {
		return fmt.Errorf("get validator public key for build check: %w", err)
	}
	state := n.consensusState.GetState()
	if state.Validators.HasAddress(pubKey.Address()) {
		return fmt.Errorf("refusing to start as a validator: %w", reason)
	}

	// The local validator set can be stale before sync or change at a later height.
	n.Logger.Error("WARNING: node started with consensus signing disabled", "reason", reason)
	n.consensusState.SetPrivValidator(disabledSigner{n.privValidator, reason})
	return nil
}

type disabledSigner struct {
	types.PrivValidator
	reason error
}

func (s disabledSigner) SignVote(string, *cmtproto.Vote) error         { return s.reason }
func (s disabledSigner) SignProposal(string, *cmtproto.Proposal) error { return s.reason }
