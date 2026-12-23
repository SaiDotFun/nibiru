use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use nibiru_bft::{EvidencePool, TxLimits, TxPool};
use nibiru_bft_types::proto::abci;
use nibiru_bft_types::*;
use nibiru_node_abci::Application;
use tokio::sync::broadcast;

use crate::error::ensure;
use crate::update::next_height;
use crate::{next_state, validate_block};
use crate::{BlockRun, CommittedBlock, Error, Result, Store};

/// Committed blocks that a slow subscriber may fall behind before it misses
/// some. It then reads them from the store.
const BLOCK_QUEUE: usize = 64;

/// Runs blocks on the application and saves the outcome: Go's `BlockExecutor`.
/// Its methods block, so call them from the consensus thread.
pub struct Executor {
    app: Arc<dyn Application>,
    store: Arc<Store>,
    pool: Arc<dyn TxPool>,
    evidence: Arc<dyn EvidencePool>,
    blocks: broadcast::Sender<Arc<CommittedBlock>>,
    runs: broadcast::Sender<Arc<BlockRun>>,
    /// Refuse blocks whose time is this far ahead of our clock.
    time_tolerance: Option<Duration>,
}

impl Executor {
    pub fn new(
        app: Arc<dyn Application>,
        store: Arc<Store>,
        pool: Arc<dyn TxPool>,
        evidence: Arc<dyn EvidencePool>,
        time_tolerance: Option<Duration>,
    ) -> Self {
        let blocks = broadcast::Sender::new(BLOCK_QUEUE);
        Self {
            app,
            store,
            pool,
            evidence,
            blocks,
            runs: broadcast::Sender::new(BLOCK_QUEUE),
            time_tolerance,
        }
    }

    /// Every block from now on, after its state is saved.
    pub fn subscribe(&self) -> broadcast::Receiver<Arc<CommittedBlock>> {
        self.blocks.subscribe()
    }

    /// Like [`Self::subscribe`], with how each block ran.
    pub fn subscribe_runs(&self) -> broadcast::Receiver<Arc<BlockRun>> {
        self.runs.subscribe()
    }

    /// A new block for the next height. `last_commit` is `None` only for the
    /// first block.
    pub fn create_proposal(
        &self,
        state: &State,
        last_commit: Option<&ExtendedCommit>,
        proposer: Address,
    ) -> Result<Block> {
        let params = &state.consensus_params;
        let height = next_height(state);
        ensure!(
            last_commit.is_some() == (height > state.initial_height),
            "wrong last commit for a proposal at height {height}"
        );
        let (evidence, evidence_bytes) =
            self.evidence.pending(params.evidence.max_bytes);
        let room = max_data_bytes(
            max_bytes(params),
            evidence_bytes,
            state.validators.len(),
        )?;
        let reap = if params.block.max_bytes == -1 {
            -1
        } else {
            room
        };
        let txs = self.pool.reap(reap, params.block.max_gas);

        let commit = last_commit
            .map(ExtendedCommit::to_commit)
            .unwrap_or_default();
        let draft = state.make_block(
            height,
            txs,
            commit.clone(),
            evidence.clone(),
            proposer.clone(),
        )?;
        let local_last_commit = match last_commit {
            Some(commit) => extended_commit_info(
                commit,
                &state.last_validators,
                params.vote_extensions_enabled(commit.height),
            )?,
            None => Default::default(),
        };
        let response =
            self.app.prepare_proposal(abci::RequestPrepareProposal {
                max_tx_bytes: room,
                misbehavior: misbehavior(&draft),
                txs: draft.txs,
                local_last_commit: Some(local_last_commit),
                height,
                time: Some(draft.header.time.into()),
                next_validators_hash: draft.header.next_validators_hash,
                proposer_address: draft.header.proposer_address,
            })?;
        let size: i64 = response.txs.iter().map(tx_size).sum();
        ensure!(
            size <= room,
            "application proposed {size} bytes, more than {room}"
        );
        Ok(
            state.make_block(
                height,
                response.txs,
                commit,
                evidence,
                proposer,
            )?,
        )
    }

    /// Checks a block against the state and the evidence pool. Block sync sets
    /// `check_last_commit` to false for a commit it has verified.
    pub fn validate(
        &self,
        state: &State,
        block: &Block,
        check_last_commit: bool,
    ) -> Result<()> {
        let latest = self.time_tolerance.map(|tolerance| {
            let now = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap_or_default();
            let nanos = now.saturating_add(tolerance).as_nanos();
            Time::from_unix_nanos(i64::try_from(nanos).unwrap_or(i64::MAX))
        });
        validate_block(state, block, latest, check_last_commit)?;
        self.evidence
            .check(&block.evidence)
            .map_err(|e| Error::Invalid(e.to_string()))
    }

    /// Asks the application whether to vote for a block that passed `validate`.
    pub fn process_proposal(
        &self,
        state: &State,
        block: &Block,
    ) -> Result<bool> {
        use abci::response_process_proposal::ProposalStatus;
        let header = &block.header;
        let response =
            self.app.process_proposal(abci::RequestProcessProposal {
                txs: block.txs.clone(),
                proposed_last_commit: Some(self.last_commit_info(state, block)?),
                misbehavior: misbehavior(block),
                hash: block.hash(),
                height: header.height,
                time: Some(header.time.into()),
                next_validators_hash: header.next_validators_hash.clone(),
                proposer_address: header.proposer_address.clone(),
            })?;
        let status = response.status();
        ensure!(
            status != ProposalStatus::Unknown,
            "application gave no answer to a proposal"
        );
        Ok(status == ProposalStatus::Accept)
    }

    /// The application's data for our precommit of `block`.
    pub fn extend_vote(
        &self,
        state: &State,
        vote: &Vote,
        block: &Block,
    ) -> Result<Bytes> {
        let header = &block.header;
        ensure!(
            (vote.height, &vote.block_id.hash) == (header.height, &block.hash()),
            "vote is for another block"
        );
        let response = self.app.extend_vote(abci::RequestExtendVote {
            hash: vote.block_id.hash.clone(),
            height: vote.height,
            time: Some(header.time.into()),
            txs: block.txs.clone(),
            proposed_last_commit: Some(self.last_commit_info(state, block)?),
            misbehavior: misbehavior(block),
            next_validators_hash: header.next_validators_hash.clone(),
            proposer_address: header.proposer_address.clone(),
        })?;
        Ok(response.vote_extension)
    }

    pub fn verify_vote_extension(&self, vote: &Vote) -> Result<bool> {
        use abci::response_verify_vote_extension::VerifyStatus;
        let response = self.app.verify_vote_extension(
            abci::RequestVerifyVoteExtension {
                hash: vote.block_id.hash.clone(),
                validator_address: vote.validator_address.clone(),
                height: vote.height,
                vote_extension: vote.extension.clone(),
            },
        )?;
        let status = response.status();
        ensure!(
            status != VerifyStatus::Unknown,
            "application gave no answer to an extension"
        );
        Ok(status == VerifyStatus::Accept)
    }

    /// Runs a block that is saved and passed `validate`, and returns the state
    /// after it. On an error the node must stop.
    pub fn apply(
        &self,
        state: &State,
        id: BlockId,
        block: Arc<Block>,
    ) -> Result<State> {
        // FinalizeBlock changes the state that CheckTx reads.
        let mut pool = self.pool.lock();
        let ran = run_block(&*self.app, &self.store, state, id.clone(), &block)?;
        let limits = tx_limits(&ran.state)?;
        pool.update(
            block.header.height,
            &block.txs,
            &ran.results.tx_results,
            limits,
        )
        .map_err(|e| Error::Invalid(format!("transaction pool: {e}")))?;
        drop(pool);

        self.evidence.update(&ran.state, &block.evidence);
        self.store.save_state(&ran.state)?;

        let block = Arc::new(CommittedBlock {
            block,
            id,
            results: Arc::new(ran.results),
        });
        // An error only means that nobody listens.
        let _ = self.blocks.send(block.clone());
        if self.runs.receiver_count() > 0 {
            let _ = self.runs.send(Arc::new(BlockRun {
                block,
                before: state.clone(),
                finalize_time: ran.finalize_time,
            }));
        }
        if ran.retain_height > 0 {
            if let Err(err) = self.store.prune(ran.retain_height, &ran.state) {
                tracing::error!(%err, retain = ran.retain_height, "could not prune blocks");
            }
        }
        Ok(ran.state)
    }

    fn last_commit_info(
        &self,
        state: &State,
        block: &Block,
    ) -> Result<abci::CommitInfo> {
        commit_info(block, state.initial_height, &state.last_validators)
    }
}

pub(crate) struct Ran {
    /// Not saved yet.
    pub state: State,
    pub results: abci::ResponseFinalizeBlock,
    pub finalize_time: Duration,
    pub retain_height: i64,
}

/// Runs a block, saves its results, and then lets the application commit. If
/// the node stops after that commit, the results complete the state.
pub(crate) fn run_block(
    app: &dyn Application,
    store: &Store,
    state: &State,
    id: BlockId,
    block: &Block,
) -> Result<Ran> {
    let begin = Instant::now();
    let results = finalize(
        app,
        store,
        block,
        state.initial_height,
        &state.last_validators,
    )?;
    let finalize_time = begin.elapsed();
    let next = next_state(state, id, &block.header, block.txs.len(), &results)?;
    store.save_results(block.header.height, &results)?;
    let retain_height = app.commit(abci::RequestCommit {})?.retain_height;
    Ok(Ran {
        state: next,
        results,
        finalize_time,
        retain_height,
    })
}

/// Calls `FinalizeBlock`. `signers` are the validators of the last commit. Fails
/// if the block ran before with other results, so the application does not
/// commit them.
pub(crate) fn finalize(
    app: &dyn Application,
    store: &Store,
    block: &Block,
    initial_height: i64,
    signers: &ValidatorSet,
) -> Result<abci::ResponseFinalizeBlock> {
    let header = &block.header;
    let results = app.finalize_block(abci::RequestFinalizeBlock {
        txs: block.txs.clone(),
        decided_last_commit: Some(commit_info(block, initial_height, signers)?),
        misbehavior: misbehavior(block),
        hash: block.hash(),
        height: header.height,
        time: Some(header.time.into()),
        next_validators_hash: header.next_validators_hash.clone(),
        proposer_address: header.proposer_address.clone(),
        header: Some(header.into()),
    })?;
    ensure!(
        results.tx_results.len() == block.txs.len(),
        "application returned {} results for {} transactions",
        results.tx_results.len(),
        block.txs.len()
    );
    if let Some(before) = store.results(header.height)? {
        ensure!(
            agree(&before, &results),
            "block {} ran again with other results: application hash {}, before {}",
            header.height,
            hex::encode_upper(&results.app_hash),
            hex::encode_upper(&before.app_hash)
        );
    }
    Ok(results)
}

/// The limits for a transaction in the block after `state`.
pub fn tx_limits(state: &State) -> Result<TxLimits> {
    let params = &state.consensus_params;
    Ok(TxLimits {
        max_bytes: max_data_bytes(max_bytes(params), 0, state.validators.len())?,
        max_gas: params.block.max_gas,
    })
}

/// Compares what all nodes must agree on. Logs and events may differ.
fn agree(
    a: &abci::ResponseFinalizeBlock,
    b: &abci::ResponseFinalizeBlock,
) -> bool {
    a.app_hash == b.app_hash
        && results_hash(&a.tx_results) == results_hash(&b.tx_results)
        && a.validator_updates == b.validator_updates
        && a.consensus_param_updates == b.consensus_param_updates
}

fn max_bytes(params: &ConsensusParams) -> i64 {
    match params.block.max_bytes {
        -1 => MAX_BLOCK_SIZE,
        max => max,
    }
}

/// Size of a transaction as an entry of a protobuf list.
fn tx_size(tx: &Bytes) -> i64 {
    let length_bytes =
        (usize::BITS - (tx.len() | 1).leading_zeros()).div_ceil(7);
    1 + i64::from(length_bytes) + tx.len() as i64
}

fn misbehavior(block: &Block) -> Vec<abci::Misbehavior> {
    block.evidence.iter().flat_map(Evidence::to_abci).collect()
}

fn abci_validator(val: &Validator) -> abci::Validator {
    abci::Validator {
        address: val.address.clone(),
        power: val.voting_power,
    }
}

/// Who signed the last commit.
fn commit_info(
    block: &Block,
    initial_height: i64,
    signers: &ValidatorSet,
) -> Result<abci::CommitInfo> {
    if block.header.height == initial_height {
        return Ok(Default::default());
    }
    let signatures = &block.last_commit.signatures;
    ensure!(
        signatures.len() == signers.len(),
        "last commit has {} signatures for {} validators",
        signatures.len(),
        signers.len()
    );
    let votes = signers
        .validators()
        .iter()
        .zip(signatures)
        .map(|(val, sig)| abci::VoteInfo {
            validator: Some(abci_validator(val)),
            block_id_flag: sig.flag as i32,
        });
    Ok(abci::CommitInfo {
        round: block.last_commit.round,
        votes: votes.collect(),
    })
}

/// [`commit_info`] with vote extensions, for the proposer's application.
fn extended_commit_info(
    commit: &ExtendedCommit,
    signers: &ValidatorSet,
    extensions: bool,
) -> Result<abci::ExtendedCommitInfo> {
    ensure!(
        commit.signatures.len() == signers.len(),
        "last commit has {} signatures for {} validators",
        commit.signatures.len(),
        signers.len()
    );
    commit.ensure_extensions(extensions)?;
    let votes =
        signers
            .validators()
            .iter()
            .zip(&commit.signatures)
            .map(|(val, sig)| abci::ExtendedVoteInfo {
                validator: Some(abci_validator(val)),
                vote_extension: sig.extension.clone(),
                extension_signature: sig.extension_signature.clone(),
                block_id_flag: sig.sig.flag as i32,
            });
    Ok(abci::ExtendedCommitInfo {
        round: commit.round,
        votes: votes.collect(),
    })
}

#[cfg(test)]
#[path = "executor_test.rs"]
mod tests;
