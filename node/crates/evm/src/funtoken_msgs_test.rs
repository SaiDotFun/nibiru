//! Replays the FunToken messages recorded from the Go keeper, and compares
//! gas, codes, events and state.

use crate::vectors_test::{batch, config, show, vectors, Block, Event, Records};
use crate::{run_funtoken_msg, BlockProgress, FunToken, Precompile};
use nibiru_node_fees::{Error, TxGas};
use nibiru_node_store::{apply, store_key, Overlay};
use nibiru_node_types::{
    AnyMsg, ExecResult, GasMeter, KvRead, KvWrite, MemStore,
};
use revm::primitives::{hex, B256};
use serde::Deserialize;

#[derive(Deserialize)]
struct File {
    block: Block,
    block_hash: String,
    proposer: String,
    tx_index: u64,
    log_count: u64,
    state: Records,
    start_delta: String,
    msgs: Vec<Msg>,
}

#[derive(Deserialize)]
struct Msg {
    name: String,
    type_url: String,
    value: String,
    sender: String,
    #[serde(flatten)]
    outcome: Outcome,
    log: String,
    data: Option<String>,
    events: Vec<Event>,
    diff: Records,
    #[serde(default)]
    before: Records,
    #[serde(default)]
    limited: Vec<Outcome>,
}

#[derive(Debug, Deserialize, PartialEq)]
struct Outcome {
    gas_limit: u64,
    gas_used: u64,
    #[serde(default)]
    codespace: String,
    #[serde(default)]
    code: u32,
}

/// Returns a description of each message that differs.
fn replay(text: &str) -> Vec<String> {
    let file: File = serde_json::from_str(text).unwrap();
    let mut state = MemStore::default();
    apply(batch(&file.state), &mut state).unwrap();
    let key = store_key("transient_bank", &[&[16][..], &[0; 8]].concat());
    state.set(&key, file.start_delta.as_bytes()).unwrap();
    let precompiles: [&dyn Precompile; 1] = [&FunToken];
    let mut block = config(&file.block, &precompiles, true);
    block.ctx.proposer = hex::decode(&file.proposer).unwrap();
    // No earlier header is in the recorded state.
    block.block_hash = &|_| B256::ZERO;
    let block_hash = file.block_hash.parse().unwrap();
    let mut progress = BlockProgress {
        tx_index: file.tx_index,
        log_count: file.log_count,
        ..Default::default()
    };

    let mut failures = vec![];
    for m in &file.msgs {
        apply(batch(&m.before), &mut state).unwrap();
        let msg = AnyMsg {
            type_url: m.type_url.clone(),
            value: hex::decode(&m.value).unwrap(),
        };
        let mut run = |gas_limit: u64| {
            let mut store = Overlay::new(&state);
            let mut gas = TxGas::finite(gas_limit);
            let result = run_funtoken_msg(
                &mut store,
                &mut gas,
                &block,
                &mut progress,
                block_hash,
                &m.sender,
                &msg,
            );
            let (codespace, code, log, result) = match result {
                Ok(result) => ("", 0, String::new(), result),
                Err(Error::Abci {
                    codespace,
                    code,
                    log,
                }) => (codespace, code, log, ExecResult::default()),
                Err(Error::Node(nibiru_node_types::Error::OutOfGas {
                    ..
                })) => ("sdk", 11, "out of gas".into(), ExecResult::default()),
                Err(e) => panic!("{}: {e}", m.name),
            };
            let outcome = Outcome {
                gas_limit,
                gas_used: gas.used(),
                codespace: codespace.into(),
                code,
            };
            (outcome, log, result, store.into_batch())
        };
        let (outcome, log, result, writes) = run(m.outcome.gas_limit);
        let mut wrong = vec![];
        let mut check = |what: &str, got: String, want: String| {
            if got != want {
                wrong.push(format!("{what}\n   got {got}\n  want {want}"));
            }
        };
        check("result", format!("{outcome:?}"), format!("{:?}", m.outcome));
        if m.outcome.code != 111_222 {
            check("log", log, m.log.clone());
        }
        let data = m.data.clone().unwrap_or_else(|| "0x".into());
        check("data", hex::encode_prefixed(&result.data), data);
        let events: Vec<Event> = result
            .events
            .into_iter()
            .map(|e| Event {
                kind: e.kind,
                attributes: e.attributes,
            })
            .collect();
        check("events", format!("{events:#?}"), format!("{:#?}", m.events));
        let mut changes = writes.clone();
        changes.retain(|k, v| {
            !k.starts_with(b"transient_") && state.get(k).unwrap() != *v
        });
        check(
            "state",
            show(&changes).join("\n"),
            show(&batch(&m.diff)).join("\n"),
        );
        for want in &m.limited {
            let (got, log, ..) = run(want.gas_limit);
            let what = format!("limited ({log})");
            check(&what, format!("{got:?}"), format!("{want:?}"));
        }
        if !wrong.is_empty() {
            failures.push(format!("{}: {}", m.name, wrong.join("\n ")));
        }
        apply(writes, &mut state).unwrap();
    }
    failures
}

fn assert_replays(text: &str) {
    let failures = replay(text);
    // The first line of each part of a description says what differs.
    let kinds: Vec<_> = failures
        .iter()
        .map(|f| {
            f.lines()
                .filter(|l| !l.starts_with("  "))
                .collect::<Vec<_>>()
        })
        .collect();
    let first: Vec<_> = failures.iter().take(4).map(String::as_str).collect();
    assert!(
        failures.is_empty(),
        "{} differ: {kinds:#?}\n{}",
        failures.len(),
        first.join("\n")
    );
}

#[test]
fn chosen_messages_match_go() {
    assert_replays(&vectors("funtoken_msgs.json"));
}

#[test]
fn mainnet_permissions_match_go() {
    assert_replays(&vectors("funtoken_msgs_mainnet.json"));
}

#[test]
fn random_messages_match_go() {
    assert_replays(&vectors("random_funtoken_msgs.json"));
}

/// Replays every file of a larger run, which the Go recorder writes there.
#[test]
#[ignore = "needs FUNTOKEN_VECTOR_DIR"]
fn a_large_run_matches_go() {
    let dir = std::env::var("FUNTOKEN_VECTOR_DIR").unwrap();
    let mut failed = false;
    for entry in std::fs::read_dir(dir).unwrap() {
        let path = entry.unwrap().path();
        let text = std::fs::read_to_string(&path).unwrap();
        let ok = std::panic::catch_unwind(|| assert_replays(&text)).is_ok();
        println!("{} equal: {ok}", path.display());
        failed |= !ok;
    }
    assert!(!failed);
}
