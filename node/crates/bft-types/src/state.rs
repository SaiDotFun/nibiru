use bytes::Bytes;
use nibiru_bft_proto::{abci, state as pb};

use crate::error::{ensure, required, Error, Result};
use crate::{
    Block, BlockId, BlockIdFlag, Commit, ConsensusParams, Evidence, Hash,
    Header, Time, ValidatorSet, Version,
};

/// The most that x/consensus lets the application ask for.
pub const MAX_COMMIT_WAIT_MILLIS: u64 = 30_000;

/// Everything needed to validate the next block: Go's `state.State`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct State {
    pub version: Version,
    /// The release that wrote this state.
    pub software: String,
    pub chain_id: String,
    pub initial_height: i64,
    /// 0 before the first block.
    pub last_block_height: i64,
    pub last_block_id: BlockId,
    pub last_block_time: Time,
    /// Validators of the block after the next one.
    pub next_validators: ValidatorSet,
    /// Validators of the next block.
    pub validators: ValidatorSet,
    /// Signers of the last block's commit. Empty before the first block.
    pub last_validators: ValidatorSet,
    pub last_height_validators_changed: i64,
    pub consensus_params: ConsensusParams,
    pub last_height_consensus_params_changed: i64,
    pub last_results_hash: Hash,
    pub app_hash: Hash,
    /// How long to wait for late precommits, if the application says.
    pub next_block_commit_wait_millis: Option<u64>,
}

impl State {
    /// The block that this node proposes at `height`.
    pub fn make_block(
        &self,
        height: i64,
        txs: Vec<Bytes>,
        last_commit: Commit,
        evidence: Vec<Evidence>,
        proposer_address: Bytes,
    ) -> Result<Block> {
        let time = if height == self.initial_height {
            self.last_block_time
        } else {
            median_time(&last_commit, &self.last_validators)?
        };
        let mut block = Block::new(height, txs, last_commit, evidence);
        block.header = Header {
            version: self.version,
            chain_id: self.chain_id.clone().into(),
            time,
            last_block_id: self.last_block_id.clone(),
            validators_hash: self.validators.hash(),
            next_validators_hash: self.next_validators.hash(),
            consensus_hash: self.consensus_params.hash(),
            app_hash: self.app_hash.clone(),
            last_results_hash: self.last_results_hash.clone(),
            proposer_address,
            ..block.header
        };
        Ok(block)
    }
}

/// Block time: the earliest vote time that more than half of the power that
/// voted for the block has reached.
pub fn median_time(commit: &Commit, validators: &ValidatorSet) -> Result<Time> {
    weighted_median(commit, validators, false)
}

/// The older rule, which also counts votes for nil and accepts exactly half.
/// Block validation must allow it for proposers that still use it.
pub fn median_time_legacy(
    commit: &Commit,
    validators: &ValidatorSet,
) -> Result<Time> {
    weighted_median(commit, validators, true)
}

fn weighted_median(
    commit: &Commit,
    validators: &ValidatorSet,
    legacy: bool,
) -> Result<Time> {
    let mut votes = Vec::with_capacity(commit.signatures.len());
    for sig in &commit.signatures {
        if sig.flag == BlockIdFlag::Absent
            || (sig.flag == BlockIdFlag::Nil && !legacy)
        {
            continue;
        }
        let (_, val) = validators
            .get_by_address(&sig.validator_address)
            .ok_or_else(|| {
                Error::Invalid("commit signer is not a validator".into())
            })?;
        votes.push((sig.timestamp, val.voting_power));
    }
    votes.sort_unstable();
    let mut left = votes.iter().map(|v| i128::from(v.1)).sum::<i128>() / 2;
    for (time, power) in votes {
        let power = i128::from(power);
        if left < power || (legacy && left == power) {
            return Ok(time);
        }
        left -= power;
    }
    Ok(Time::ZERO)
}

impl TryFrom<pb::State> for State {
    type Error = Error;
    fn try_from(s: pb::State) -> Result<Self> {
        let version = s.version.unwrap_or_default();
        let commit_wait = s.next_block_commit_wait.map(|w| w.milliseconds);
        ensure!(
            commit_wait.unwrap_or(0) <= MAX_COMMIT_WAIT_MILLIS,
            "next block commit wait exceeds {MAX_COMMIT_WAIT_MILLIS} ms"
        );
        Ok(Self {
            version: version.consensus.into(),
            software: version.software,
            chain_id: s.chain_id,
            initial_height: s.initial_height,
            last_block_height: s.last_block_height,
            last_block_id: s.last_block_id.try_into()?,
            last_block_time: s.last_block_time.try_into()?,
            next_validators: required(s.next_validators, "next validators")?
                .try_into()?,
            validators: required(s.validators, "validators")?.try_into()?,
            last_validators: if s.last_block_height >= 1 {
                required(s.last_validators, "last validators")?.try_into()?
            } else {
                ValidatorSet::default()
            },
            last_height_validators_changed: s.last_height_validators_changed,
            consensus_params: s
                .consensus_params
                .unwrap_or_default()
                .try_into()?,
            last_height_consensus_params_changed: s
                .last_height_consensus_params_changed,
            last_results_hash: s.last_results_hash,
            app_hash: s.app_hash,
            next_block_commit_wait_millis: commit_wait,
        })
    }
}

impl From<&State> for pb::State {
    fn from(s: &State) -> Self {
        Self {
            version: Some(pb::Version {
                consensus: Some(s.version.into()),
                software: s.software.clone(),
            }),
            chain_id: s.chain_id.clone(),
            initial_height: s.initial_height,
            last_block_height: s.last_block_height,
            last_block_id: Some((&s.last_block_id).into()),
            last_block_time: Some(s.last_block_time.into()),
            next_validators: Some((&s.next_validators).into()),
            validators: Some((&s.validators).into()),
            last_validators: (s.last_block_height >= 1)
                .then(|| (&s.last_validators).into()),
            last_height_validators_changed: s.last_height_validators_changed,
            consensus_params: Some((&s.consensus_params).into()),
            last_height_consensus_params_changed: s
                .last_height_consensus_params_changed,
            last_results_hash: s.last_results_hash.clone(),
            app_hash: s.app_hash.clone(),
            next_block_commit_wait: s
                .next_block_commit_wait_millis
                .map(|milliseconds| abci::CommitWait { milliseconds }),
        }
    }
}
