use nibiru_bft_types::proto::abci;
use nibiru_bft_types::*;
use nibiru_node_abci::Application;

use crate::error::ensure;
use crate::executor::{finalize, run_block};
use crate::update::next_height;
use crate::{
    init_chain_state, next_state, validate_block, Genesis, Result, Store,
};

/// `ABCIVersion` and `P2PProtocol` in `bft/version`.
const ABCI_VERSION: &str = "2.0.0";
const P2P_PROTOCOL: u64 = 8;

/// Brings the application, the block store and the state to the same height
/// after a restart, and returns the state: Go's `Handshaker`.
///
/// `genesis` matters only before the first block and to an application that
/// starts over.
pub fn handshake(
    app: &dyn Application,
    store: &Store,
    genesis: &Genesis,
) -> Result<State> {
    let info = app_info(app)?;
    let app_height = info.last_block_height;
    ensure!(app_height >= 0, "application reports height {app_height}");
    let mut state = store.state()?.unwrap_or_else(|| genesis.state.clone());
    let blocks = store.height()?;
    if state.last_block_height == 0 {
        state.version.app = info.app_version;
    }

    let mut app_hash = info.last_block_app_hash;
    if app_height == 0 {
        let answer = app.init_chain(init_chain_request(genesis))?;
        app_hash = answer.app_hash.clone();
        if app_hash.is_empty() {
            app_hash = genesis.state.app_hash.clone();
        }
        if state.last_block_height == 0 {
            state = init_chain_state(state, &answer)?;
            if blocks == 0 {
                // InitChain can load the wait from an imported genesis.
                let info = app_info(app)?;
                ensure!(
                    info.last_block_height == 0,
                    "application is past genesis"
                );
                state.next_block_commit_wait_millis = commit_wait(&info)?;
            }
            store.save_state(&state)?;
        }
    }

    let done = state.last_block_height;
    if blocks == 0 {
        // Genesis, or a snapshot: there is nothing to replay.
        ensure!(
            app_height == done,
            "application is at height {app_height} and consensus at {done}, without blocks"
        );
    } else {
        ensure!(
            blocks == done || blocks == next_height(&state),
            "last block is {blocks} but the state is after {done}"
        );
        ensure!(
            app_height <= blocks,
            "application is at {app_height}, past block {blocks}"
        );
        app_hash = replay(app, store, &mut state, app_height, blocks, app_hash)?;
    }
    ensure!(
        app_hash == state.app_hash,
        "application has hash {} after block {}, expected {}",
        hex::encode_upper(&app_hash),
        state.last_block_height,
        hex::encode_upper(&state.app_hash)
    );

    // A snapshot, or a state from before this field, has no wait.
    if state.last_block_height > 0
        && state.next_block_commit_wait_millis.is_none()
    {
        let info = app_info(app)?;
        if info.last_block_height == state.last_block_height
            && info.last_block_app_hash == state.app_hash
            && info.next_block_commit_wait.is_some()
        {
            state.next_block_commit_wait_millis = commit_wait(&info)?;
            store.save_state(&state)?;
        }
    }
    Ok(state)
}

/// Runs the blocks after `app_height` and completes the state if it is one
/// block behind. Returns the application's hash.
fn replay(
    app: &dyn Application,
    store: &Store,
    state: &mut State,
    app_height: i64,
    blocks: i64,
    mut app_hash: Hash,
) -> Result<Hash> {
    let first = if app_height == 0 {
        state.initial_height
    } else {
        app_height + 1
    };
    let base = store.base()?;
    ensure!(
        first > blocks || first >= base,
        "application needs block {first}, but the first stored one is {base}"
    );
    // The store may have discarded the results that `finalize` compares with.
    // The next header has their hash.
    let mut results_hash = None;
    // The state already covers these, so only the application runs them.
    for height in first..=state.last_block_height {
        let block = load(store, height)?;
        check_header(&app_hash, results_hash.as_ref(), &block)?;
        let signers = if height == state.initial_height {
            ValidatorSet::default()
        } else {
            let signers = store.validators(height - 1)?;
            required(signers, "validators", height - 1)?
        };
        let results =
            finalize(app, store, &block, state.initial_height, &signers)?;
        results_hash = Some(nibiru_bft_types::results_hash(&results.tx_results));
        app_hash = results.app_hash;
        app.commit(abci::RequestCommit {})?;
    }
    if blocks == state.last_block_height {
        return Ok(app_hash);
    }

    let block = load(store, blocks)?;
    let id = required(store.meta(blocks)?, "block meta", blocks)?.block_id;
    validate_block(state, &block, None, true)?;
    *state = if app_height == blocks {
        // The application committed, but the state was not saved.
        let results = required(store.results(blocks)?, "results", blocks)?;
        next_state(state, id, &block.header, block.txs.len(), &results)?
    } else {
        check_header(&app_hash, results_hash.as_ref(), &block)?;
        let ran = run_block(app, store, state, id, &block)?;
        app_hash = ran.state.app_hash.clone();
        ran.state
    };
    store.save_state(state)?;
    Ok(app_hash)
}

/// A header holds the application's hash and the hash of the results after the
/// block before it. `results_hash` is `None` if that block did not run now.
fn check_header(
    app_hash: &Hash,
    results_hash: Option<&Hash>,
    block: &Block,
) -> Result<()> {
    ensure!(
        *app_hash == block.header.app_hash,
        "application has hash {} before block {}, expected {}",
        hex::encode_upper(app_hash),
        block.header.height,
        hex::encode_upper(&block.header.app_hash)
    );
    ensure!(
        results_hash.is_none_or(|h| *h == block.header.last_results_hash),
        "block {} ran again with other results",
        block.header.height - 1
    );
    Ok(())
}

fn load(store: &Store, height: i64) -> Result<Block> {
    required(store.block(height)?, "block", height)
}

fn required<T>(value: Option<T>, what: &str, height: i64) -> Result<T> {
    value.ok_or_else(|| {
        crate::Error::Invalid(format!("no {what} for height {height}"))
    })
}

fn app_info(app: &dyn Application) -> Result<abci::ResponseInfo> {
    Ok(app.info(abci::RequestInfo {
        version: env!("CARGO_PKG_VERSION").into(),
        block_version: BLOCK_PROTOCOL,
        p2p_version: P2P_PROTOCOL,
        abci_version: ABCI_VERSION.into(),
    })?)
}

fn commit_wait(info: &abci::ResponseInfo) -> Result<Option<u64>> {
    let wait = info.next_block_commit_wait.as_ref().map(|w| w.milliseconds);
    ensure!(
        wait.unwrap_or(0) <= MAX_COMMIT_WAIT_MILLIS,
        "next block commit wait exceeds {MAX_COMMIT_WAIT_MILLIS} ms"
    );
    Ok(wait)
}

fn init_chain_request(genesis: &Genesis) -> abci::RequestInitChain {
    let state = &genesis.state;
    let validators =
        state
            .validators
            .validators()
            .iter()
            .map(|val| abci::ValidatorUpdate {
                pub_key: Some((&val.pub_key).into()),
                power: val.voting_power,
            });
    abci::RequestInitChain {
        time: Some(state.last_block_time.into()),
        chain_id: state.chain_id.clone(),
        consensus_params: Some((&state.consensus_params).into()),
        validators: validators.collect(),
        app_state_bytes: genesis.app_state.clone(),
        initial_height: state.initial_height,
    }
}

#[cfg(test)]
#[path = "handshake_test.rs"]
mod tests;
