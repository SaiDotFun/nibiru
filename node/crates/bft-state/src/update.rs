use nibiru_bft_types::proto::abci::{
    ResponseFinalizeBlock, ResponseInitChain, ValidatorUpdate,
};
use nibiru_bft_types::{
    results_hash, BlockId, ConsensusParams, Hash, Header, State, Time,
    Validator, ValidatorSet, Version, BLOCK_PROTOCOL, MAX_COMMIT_WAIT_MILLIS,
};

use crate::error::ensure;
use crate::Result;

pub(crate) fn next_height(state: &State) -> i64 {
    match state.last_block_height {
        0 => state.initial_height,
        last => last + 1,
    }
}

/// The state that a genesis file describes. [`init_chain_state`] completes it.
pub fn genesis_state(
    chain_id: String,
    time: Time,
    initial_height: i64,
    params: ConsensusParams,
    validators: ValidatorSet,
    app_hash: Hash,
) -> State {
    let mut next_validators = validators.clone();
    if !next_validators.is_empty() {
        next_validators.increment_proposer_priority(1);
    }
    State {
        version: Version {
            block: BLOCK_PROTOCOL,
            app: 0,
        },
        software: env!("CARGO_PKG_VERSION").into(),
        chain_id,
        initial_height,
        last_block_height: 0,
        last_block_id: BlockId::default(),
        last_block_time: time,
        next_validators,
        validators,
        last_validators: ValidatorSet::default(),
        last_height_validators_changed: initial_height,
        consensus_params: params,
        last_height_consensus_params_changed: initial_height,
        last_results_hash: Hash::new(),
        app_hash,
        next_block_commit_wait_millis: None,
    }
}

/// The genesis state with what the application answered to `InitChain`. It may
/// replace the validators, the parameters and the app hash.
pub fn init_chain_state(
    mut state: State,
    response: &ResponseInitChain,
) -> Result<State> {
    if !response.app_hash.is_empty() {
        state.app_hash = response.app_hash.clone();
    }
    if !response.validators.is_empty() {
        state.validators = ValidatorSet::new(validators(&response.validators)?)?;
        state.next_validators = state.validators.clone();
        state.next_validators.increment_proposer_priority(1);
    }
    ensure!(
        !state.validators.is_empty(),
        "no validators in genesis or from InitChain"
    );
    if let Some(update) = &response.consensus_params {
        state.consensus_params = state.consensus_params.updated(update)?;
        state.consensus_params.validate()?;
        state.version.app = state.consensus_params.app_version;
    }
    state.last_results_hash = results_hash(&[]);
    Ok(state)
}

fn validators(updates: &[ValidatorUpdate]) -> Result<Vec<Validator>> {
    updates
        .iter()
        .cloned()
        .map(|update| Ok(update.try_into()?))
        .collect()
}

/// The state after a block that the application has executed: Go's
/// `updateState` with the checks around it.
pub fn next_state(
    state: &State,
    id: BlockId,
    header: &Header,
    num_txs: usize,
    results: &ResponseFinalizeBlock,
) -> Result<State> {
    let height = header.height;
    ensure!(
        results.tx_results.len() == num_txs,
        "application returned {} results for {num_txs} transactions",
        results.tx_results.len()
    );
    let commit_wait = results
        .next_block_commit_wait
        .as_ref()
        .map(|w| w.milliseconds);
    ensure!(
        commit_wait.unwrap_or(0) <= MAX_COMMIT_WAIT_MILLIS,
        "next block commit wait exceeds {MAX_COMMIT_WAIT_MILLIS} ms"
    );

    // A change at this height applies two heights later.
    let mut next_validators = state.next_validators.clone();
    let mut validators_changed = state.last_height_validators_changed;
    if !results.validator_updates.is_empty() {
        next_validators.update(validators(&results.validator_updates)?)?;
        validators_changed = height + 2;
    }
    next_validators.increment_proposer_priority(1);

    // New parameters apply to the next height.
    let mut params = state.consensus_params.clone();
    let mut params_changed = state.last_height_consensus_params_changed;
    let mut version = state.version;
    if let Some(update) = &results.consensus_param_updates {
        params = params.updated(update)?;
        params.validate()?;
        state.consensus_params.validate_update(update, height)?;
        version.app = params.app_version;
        params_changed = height + 1;
    }

    Ok(State {
        version,
        software: state.software.clone(),
        chain_id: state.chain_id.clone(),
        initial_height: state.initial_height,
        last_block_height: height,
        last_block_id: id,
        last_block_time: header.time,
        next_validators,
        validators: state.next_validators.clone(),
        last_validators: state.validators.clone(),
        last_height_validators_changed: validators_changed,
        consensus_params: params,
        last_height_consensus_params_changed: params_changed,
        last_results_hash: results_hash(&results.tx_results),
        app_hash: results.app_hash.clone(),
        next_block_commit_wait_millis: commit_wait,
    })
}
