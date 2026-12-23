use crate::abci::*;
use bytes::Bytes;
use nibiru_node_types::Result;

/// Keeps the leading transactions that fit in `max_tx_bytes`. With vote
/// extensions on, consensus offers the whole mempool, so a proposal must cut it.
pub fn fit_txs(mut txs: Vec<Bytes>, max_tx_bytes: i64) -> Vec<Bytes> {
    let mut left = u64::try_from(max_tx_bytes).unwrap_or(0);
    let fit = txs
        .iter()
        .take_while(|tx| {
            // Consensus counts each transaction as a protobuf list entry.
            let size = 1 + prost::length_delimiter_len(tx.len()) + tx.len();
            let rest = left.checked_sub(size as u64);
            left = rest.unwrap_or(0);
            rest.is_some()
        })
        .count();
    txs.truncate(fit);
    txs
}

/// The state machine that consensus drives.
///
/// CometBFT opens four connections: consensus, mempool, query and snapshot.
/// Calls on one connection arrive in order, one at a time. Calls on different
/// connections run at the same time on different threads, so a slow query does
/// not delay a block. The application guards whatever state they share.
///
/// Return an error only when the node must stop: consensus halts on it. Report
/// a rejected transaction through the response's `code`. An error from `query`
/// is the exception: it becomes a response with a code, and the node goes on.
pub trait Application: Send + Sync + 'static {
    // Query connection.
    fn info(&self, request: RequestInfo) -> Result<ResponseInfo>;
    fn query(&self, request: RequestQuery) -> Result<ResponseQuery>;

    // Mempool connection.
    fn check_tx(&self, request: RequestCheckTx) -> Result<ResponseCheckTx>;

    // Consensus connection.
    fn init_chain(&self, request: RequestInitChain)
        -> Result<ResponseInitChain>;
    fn finalize_block(
        &self,
        request: RequestFinalizeBlock,
    ) -> Result<ResponseFinalizeBlock>;
    fn commit(&self, request: RequestCommit) -> Result<ResponseCommit>;

    /// Keeps the mempool's order and drops what does not fit in the block.
    fn prepare_proposal(
        &self,
        request: RequestPrepareProposal,
    ) -> Result<ResponsePrepareProposal> {
        let txs = fit_txs(request.txs, request.max_tx_bytes);
        Ok(ResponsePrepareProposal { txs })
    }

    fn process_proposal(
        &self,
        _: RequestProcessProposal,
    ) -> Result<ResponseProcessProposal> {
        Ok(ResponseProcessProposal {
            status: response_process_proposal::ProposalStatus::Accept.into(),
        })
    }

    fn extend_vote(&self, _: RequestExtendVote) -> Result<ResponseExtendVote> {
        Ok(Default::default())
    }

    fn verify_vote_extension(
        &self,
        _: RequestVerifyVoteExtension,
    ) -> Result<ResponseVerifyVoteExtension> {
        Ok(ResponseVerifyVoteExtension {
            status: response_verify_vote_extension::VerifyStatus::Accept.into(),
        })
    }

    // Snapshot connection. The defaults offer no snapshots and refuse to
    // restore one.
    fn list_snapshots(
        &self,
        _: RequestListSnapshots,
    ) -> Result<ResponseListSnapshots> {
        Ok(Default::default())
    }

    fn offer_snapshot(
        &self,
        _: RequestOfferSnapshot,
    ) -> Result<ResponseOfferSnapshot> {
        Ok(ResponseOfferSnapshot {
            result: response_offer_snapshot::Result::Abort.into(),
        })
    }

    fn load_snapshot_chunk(
        &self,
        _: RequestLoadSnapshotChunk,
    ) -> Result<ResponseLoadSnapshotChunk> {
        Ok(Default::default())
    }

    fn apply_snapshot_chunk(
        &self,
        _: RequestApplySnapshotChunk,
    ) -> Result<ResponseApplySnapshotChunk> {
        Ok(ResponseApplySnapshotChunk {
            result: response_apply_snapshot_chunk::Result::Abort.into(),
            ..Default::default()
        })
    }
}
