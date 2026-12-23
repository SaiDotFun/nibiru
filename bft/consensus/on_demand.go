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

// RequestBlock asks for the block at height even if the mempool is empty. A
// request made before consensus is ready for that height can be lost, so repeat
// it until the block is committed. It needs config.OnDemandBlocks.
func (cs *State) RequestBlock(height int64) {
	select {
	case cs.blockRequests <- height:
	default:
	}
}
