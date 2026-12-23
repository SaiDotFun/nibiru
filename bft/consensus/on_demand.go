package consensus

// HoldProposals runs submit while this node cannot build a block. Transactions
// that submit adds to the mempool are then candidates for the same block.
// It needs config.OnDemandBlocks. submit must not read the consensus state,
// because consensus can wait for the hold with that state locked.
func (cs *State) HoldProposals(submit func()) {
	cs.proposalMtx.Lock()
	defer cs.proposalMtx.Unlock()
	submit()
}

// RequestBlock asks for a block even if the mempool is empty. Consensus ignores
// the request while it is already working on a block, so callers that need a
// new height must repeat it. It needs config.OnDemandBlocks.
func (cs *State) RequestBlock() {
	select {
	case cs.blockRequests <- struct{}{}:
	default:
	}
}
