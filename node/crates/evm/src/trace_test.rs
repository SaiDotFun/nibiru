//! Traces the messages of the other vector files and compares the JSON with
//! what Go's `TraceEthTxMsg` returned for them.

use crate::vectors_test::{batch, config, vectors, Block, Records, Tx};
use crate::{
    trace, transact, transact_until, FunToken, Message, MessageError,
    Precompile, StepOptions, Trace,
};
use nibiru_node_store::apply;
use nibiru_node_types::MemStore;
use revm::primitives::{address, hex, keccak256, B256};
use serde::Deserialize;
use std::collections::BTreeMap;
use std::time::{Duration, Instant};

#[derive(Deserialize)]
struct File {
    block: Block,
    state: Records,
    txs: Vec<Tx>,
    limit_abi: bool,
}

/// The same options as in `trace_test.go`.
fn options() -> [Trace; 5] {
    let steps = StepOptions::default;
    [
        Trace::Calls {
            only_top_call: false,
        },
        Trace::Calls {
            only_top_call: true,
        },
        Trace::Steps(steps()),
        Trace::Steps(StepOptions {
            enable_memory: true,
            enable_return_data: true,
            disable_stack: true,
            ..steps()
        }),
        Trace::Steps(StepOptions {
            disable_storage: true,
            limit: 7,
            ..steps()
        }),
    ]
}

/// The first place where two long texts differ.
fn difference(got: &str, want: &str) -> String {
    let at = got
        .bytes()
        .zip(want.bytes())
        .take_while(|(a, b)| a == b)
        .count();
    let show = |s: &str| {
        String::from_utf8_lossy(
            &s.as_bytes()[at.saturating_sub(300)..(at + 200).min(s.len())],
        )
        .into_owned()
    };
    format!("    rust ..{}\n    go   ..{}", show(got), show(want))
}

fn compare(read: &dyn Fn(&str) -> String) {
    let files: BTreeMap<String, Vec<Option<Vec<String>>>> =
        serde_json::from_str(&read("traces.json")).unwrap();
    let expected: usize = files.values().flatten().flatten().map(Vec::len).sum();
    let (mut wrong, mut total) = (vec![], 0);
    for (name, wants) in files {
        let file: File =
            serde_json::from_str(&read(&format!("{name}.json"))).unwrap();
        assert_eq!(file.txs.len(), wants.len(), "{name}");
        let mut state = MemStore::default();
        apply(batch(&file.state), &mut state).unwrap();
        let precompiles: [&dyn Precompile; 1] = [&FunToken];
        let mut block = config(&file.block, &precompiles, file.limit_abi);
        // The test app keeps no headers of earlier blocks.
        block.block_hash = &|_| B256::ZERO;
        let mut last_error = None;
        for (tx, wants) in file.txs.iter().zip(wants) {
            apply(batch(&tx.before), &mut state).unwrap();
            // None if Go put a path of its own source into an answer.
            let wants = wants.unwrap_or_default();
            for (i, (what, want)) in options().iter().zip(wants).enumerate() {
                let got = trace(
                    &state,
                    &block,
                    &tx.message(),
                    &mut last_error,
                    what,
                    None,
                )
                .unwrap_or_else(|e| format!("error: {e}"));
                total += 1;
                let hashed = || hex::encode_prefixed(keccak256(&got));
                let failed = want.starts_with("error: ")
                    && want.ends_with(got.trim_start_matches("error: "));
                if got != want && hashed() != want && !failed {
                    wrong.push(format!(
                        "{name}, {}, options {i}:\n{}",
                        tx.name,
                        difference(&got, &want)
                    ));
                }
            }
            transact(&state, &block, &tx.message(), &mut last_error).unwrap();
            apply(batch(&tx.diff), &mut state).unwrap();
        }
    }
    // The last line of a complete comparison. Without it nothing was compared.
    println!(
        "{total} of {expected} traces compared, {} differ",
        wrong.len()
    );
    assert!(total == expected && total > 0);
    assert!(
        wrong.is_empty(),
        "{} of {total} differ\n{}",
        wrong.len(),
        wrong[..wrong.len().min(30)].join("\n")
    );
}

#[test]
fn traces_match_go() {
    compare(&|name| vectors(name));
}

/// Compares a large run: the folders written with `VECTOR_DIR`.
#[test]
#[ignore = "needs TRACE_DIRS, separated by colons"]
fn trace_folders_match_go() {
    let dirs = std::env::var("TRACE_DIRS").unwrap();
    std::thread::scope(|s| {
        for dir in dirs.split(':') {
            s.spawn(move || {
                compare(&|name| {
                    std::fs::read_to_string(format!("{dir}/{name}")).unwrap()
                });
            });
        }
    });
}

fn scenario() -> (File, MemStore) {
    let file: File = serde_json::from_str(&vectors("scenarios.json")).unwrap();
    let mut state = MemStore::default();
    apply(batch(&file.state), &mut state).unwrap();
    (file, state)
}

#[test]
fn a_trace_changes_no_result() {
    let (file, state) = scenario();
    let block = config(&file.block, &[], true);
    let msg = file
        .txs
        .iter()
        .find(|t| t.name == "count")
        .unwrap()
        .message();
    let run = || {
        let out = transact(&state, &block, &msg, &mut None).unwrap();
        (out.receipt, out.logs, out.events, out.writes)
    };
    let before = run();
    for what in options() {
        trace(&state, &block, &msg, &mut None, &what, None).unwrap();
        assert_eq!(run(), before);
    }
}

#[test]
fn a_run_stops_at_its_deadline() {
    let (file, state) = scenario();
    let block = config(&file.block, &[], true);
    // JUMPDEST PUSH0 JUMP as init code repeats until its gas is gone.
    let msg = Message {
        from: address!("00000000000000000000000000000000000a11ce"),
        gas_limit: 1_000_000,
        data: vec![0x5b, 0x5f, 0x56].into(),
        ..Default::default()
    };
    let run =
        |deadline| transact_until(&state, &block, &msg, &mut None, deadline);
    let past = run(Instant::now());
    assert!(matches!(past, Err(MessageError::Deadline)), "{past:?}");
    // With time left, the result is that of a run without a deadline.
    let ample = run(Instant::now() + Duration::from_secs(600)).unwrap();
    let plain = transact(&state, &block, &msg, &mut None).unwrap();
    assert_eq!(ample.receipt, plain.receipt);
    assert_eq!(ample.writes, plain.writes);
}
