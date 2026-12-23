use nibiru_bft_types::{
    evidence_size, median_time, median_time_legacy, Block, State, Time,
};

use crate::error::ensure;
use crate::update::next_height;
use crate::Result;

/// Checks a block against the state before it: Go's `validateBlock`. The
/// evidence pool checks the evidence itself.
///
/// `latest` is the first block time to refuse as too far in the future, if the
/// node has such a limit. Block sync sets `check_last_commit` to false for a
/// commit that it has verified already.
pub fn validate_block(
    state: &State,
    block: &Block,
    latest: Option<Time>,
    check_last_commit: bool,
) -> Result<()> {
    block.validate()?;
    let header = &block.header;
    let height = next_height(state);
    ensure!(
        header.version == state.version,
        "wrong block version {:?}",
        header.version
    );
    ensure!(
        header.chain_id == state.chain_id,
        "wrong chain ID {:?}",
        header.chain_id
    );
    ensure!(
        header.height == height,
        "wrong block height {}, expected {height}",
        header.height
    );
    ensure!(
        header.last_block_id == state.last_block_id,
        "wrong LastBlockID"
    );
    ensure!(header.app_hash == state.app_hash, "wrong AppHash");
    ensure!(
        header.consensus_hash == state.consensus_params.hash(),
        "wrong ConsensusHash"
    );
    ensure!(
        header.last_results_hash == state.last_results_hash,
        "wrong LastResultsHash"
    );
    ensure!(
        header.validators_hash == state.validators.hash(),
        "wrong ValidatorsHash"
    );
    ensure!(
        header.next_validators_hash == state.next_validators.hash(),
        "wrong NextValidatorsHash"
    );

    let first = height == state.initial_height;
    if first {
        ensure!(
            block.last_commit.signatures.is_empty(),
            "first block has a LastCommit"
        );
    } else if check_last_commit {
        state.last_validators.verify_commit(
            &state.chain_id,
            &state.last_block_id,
            height - 1,
            &block.last_commit,
        )?;
    }

    // The round in which the block was first proposed is unknown, so any
    // validator may be its proposer.
    ensure!(
        state
            .validators
            .get_by_address(&header.proposer_address)
            .is_some(),
        "proposer is not a validator"
    );

    if let Some(latest) = latest {
        ensure!(
            header.time < latest,
            "block time {:?} is too far in the future",
            header.time
        );
    }
    if first {
        ensure!(
            header.time == state.last_block_time,
            "first block has not the genesis time"
        );
    } else {
        ensure!(
            header.time > state.last_block_time,
            "block time did not advance"
        );
        let (commit, validators) = (&block.last_commit, &state.last_validators);
        ensure!(
            header.time == median_time(commit, validators)?
                || header.time == median_time_legacy(commit, validators)?,
            "block time {:?} is not the median of the last commit",
            header.time
        );
    }

    let (size, max) = (
        evidence_size(&block.evidence),
        state.consensus_params.evidence.max_bytes,
    );
    ensure!(size <= max, "evidence has {size} bytes, more than {max}");
    Ok(())
}

#[cfg(test)]
#[path = "validate_test.rs"]
mod tests;
