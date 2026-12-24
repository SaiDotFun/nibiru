//! The consensus parameters that the x-consensus contract sets.

use nibiru_bft_proto::{types as pb, Duration};
use nibiru_bft_types as bft;
use nibiru_node_fees::{module_address, TxGas};
use nibiru_node_store::{store_key, Overlay};
use nibiru_node_types::{Event, KvRead, KvWrite};
use nibiru_node_wasm_host::{Ctx, State};
use serde::Deserialize;

use crate::block::{consensus_params, set_consensus_params};
use crate::mint::tolerate;
use crate::modules::Modules;
use crate::steps::Block;
use crate::Result;

const QUERY_GAS: u64 = 1_000_000;
const MAX_COMMIT_WAIT_MS: u64 = 30_000;
const NANOS: i64 = 1_000_000_000;

#[derive(Deserialize)]
struct Params {
    block: BlockLimits,
    evidence: Evidence,
    validator: Keys,
    /// shortcut: only checked. The consensus engine needs it once the chain
    /// sets it.
    min_block_commit_duration_ms: Option<u64>,
}

#[derive(Deserialize)]
struct BlockLimits {
    max_bytes: String,
    max_gas: String,
}

#[derive(Deserialize)]
struct Evidence {
    max_age_num_blocks: String,
    max_age_duration_ns: String,
    max_bytes: String,
}

#[derive(Deserialize)]
struct Keys {
    pub_key_types: Vec<String>,
}

/// Copies the contract's parameters into the consensus store, as the last step
/// of a block. A contract that fails or returns bad ones changes nothing.
pub(crate) fn refresh_consensus(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
) -> Result<Vec<Event>> {
    let Some(contract) = find_contract(&*state, "xconsensus")? else {
        return Ok(vec![]);
    };
    let run = &mut State {
        store: &mut Overlay::new(&*state),
        gas: &mut TxGas::finite(QUERY_GAS),
        events: &mut vec![],
    };
    let ctx = &Ctx::new(block.ctx);
    let answer =
        modules
            .wasm
            .query_smart(ctx, run, &contract, br#"{"params":{}}"#);
    let answer = match answer {
        Ok(answer) => answer,
        Err(error) => {
            report(&tolerate(error)?);
            return Ok(vec![]);
        }
    };
    let stored = consensus_params(&*state)?.unwrap_or_default();
    match parse(&answer) {
        Ok(mut next) => {
            // x/upgrade owns the version.
            next.version = stored.version.clone();
            if next != stored {
                set_consensus_params(state, &next)?;
            }
        }
        Err(error) => report(&error),
    }
    Ok(vec![])
}

fn report(error: &str) {
    eprintln!("x-consensus refresh failed, the parameters stay: {error}");
}

/// The first contract that the module account `creator` created. x-consensus
/// and x-upgrade are found this way.
pub(crate) fn find_contract(
    state: &dyn KvRead,
    creator: &str,
) -> Result<Option<Vec<u8>>> {
    let creator = module_address(creator);
    let start =
        store_key("wasm", &[&[9, creator.len() as u8], &creator[..]].concat());
    // After the creator come the position in the chain, of 16 bytes, and the
    // contract's address.
    let end = [&start[..], &[0xFF; 17]].concat();
    let first = state.range(Some(&start), Some(&end), false)?.next();
    let Some(record) = first else {
        return Ok(None);
    };
    Ok(Some(record?.0[start.len() + 16..].to_vec()))
}

fn parse(answer: &[u8]) -> std::result::Result<pb::ConsensusParams, String> {
    let params: Params =
        serde_json::from_slice(answer).map_err(|e| e.to_string())?;
    if let Some(ms) = params.min_block_commit_duration_ms {
        if ms > MAX_COMMIT_WAIT_MS {
            return Err(format!(
                "min_block_commit_duration_ms {ms} exceeds the {MAX_COMMIT_WAIT_MS} ms cap"
            ));
        }
    }
    let int = |text: &str| text.parse::<i64>().map_err(|e| e.to_string());
    let checked = bft::ConsensusParams {
        block: bft::BlockParams {
            max_bytes: int(&params.block.max_bytes)?,
            max_gas: int(&params.block.max_gas)?,
        },
        evidence: bft::EvidenceParams {
            max_age_num_blocks: int(&params.evidence.max_age_num_blocks)?,
            max_age_nanos: int(&params.evidence.max_age_duration_ns)?,
            max_bytes: int(&params.evidence.max_bytes)?,
        },
        pub_key_types: params.validator.pub_key_types,
        ..Default::default()
    };
    checked.validate().map_err(|e| e.to_string())?;
    let bft::ConsensusParams {
        block, evidence, ..
    } = checked;
    Ok(pb::ConsensusParams {
        block: Some(pb::BlockParams {
            max_bytes: block.max_bytes,
            max_gas: block.max_gas,
        }),
        evidence: Some(pb::EvidenceParams {
            max_age_num_blocks: evidence.max_age_num_blocks,
            max_age_duration: Some(Duration {
                seconds: evidence.max_age_nanos / NANOS,
                nanos: (evidence.max_age_nanos % NANOS) as i32,
            }),
            max_bytes: evidence.max_bytes,
        }),
        validator: Some(pb::ValidatorParams {
            pub_key_types: checked.pub_key_types,
        }),
        ..Default::default()
    })
}

#[cfg(test)]
mod tests {
    use nibiru_node_types::{BlockCtx, MemStore};

    use super::*;
    use crate::go_block_test::{code, recorded_state};
    use crate::steps::tests::modules;

    /// The x-consensus contract as a Go node created it.
    #[test]
    fn the_store_follows_the_contract() {
        let dir = tempfile::tempdir().unwrap();
        let modules = modules(dir.path());
        modules.wasm.restore_code(&code("consensus")).unwrap();
        let mut state = MemStore::default();
        for (key, value) in recorded_state() {
            state.set(&key, &value).unwrap();
        }
        let ctx = BlockCtx {
            height: 9,
            time_unix_nanos: 1,
            ..Default::default()
        };
        let block = Block {
            ctx: &ctx,
            header: &Default::default(),
            votes: &[],
            misbehavior: &[],
        };
        let run = |state: &mut MemStore| {
            refresh_consensus(&modules, state, &block).unwrap();
            consensus_params(&*state).unwrap().unwrap()
        };
        let before = consensus_params(&state).unwrap().unwrap();
        assert!(find_contract(&state, "xconsensus").unwrap().is_some());
        assert_eq!(run(&mut state), before, "Go already copied them");

        let mut other = before.clone();
        other.block.as_mut().unwrap().max_gas = 5;
        other.version = Some(pb::VersionParams { app: 3 });
        set_consensus_params(&mut state, &other).unwrap();
        let after = run(&mut state);
        assert_eq!(after.version, other.version);
        assert_eq!(after.block, before.block);
    }

    #[test]
    fn bad_parameters_are_refused() {
        let answer = |max_gas: &str, wait: &str| {
            format!(
                r#"{{"block":{{"max_bytes":"1000","max_gas":"{max_gas}"}},"evidence":{{"max_age_num_blocks":"9","max_age_duration_ns":"1500000000","max_bytes":"10"}},"validator":{{"pub_key_types":["ed25519"]}},"min_block_commit_duration_ms":{wait}}}"#
            )
        };
        let good = parse(answer("-1", "null").as_bytes()).unwrap();
        let age = good.evidence.unwrap().max_age_duration.unwrap();
        assert_eq!((age.seconds, age.nanos), (1, 500_000_000));
        assert!(parse(answer("-1", "30000").as_bytes()).is_ok());
        assert!(parse(answer("-1", "30001").as_bytes()).is_err());
        assert!(parse(answer("-2", "null").as_bytes()).is_err());
    }
}
