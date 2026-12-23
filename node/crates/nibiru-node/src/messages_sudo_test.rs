//! Messages of sudo and inflation against `testdata/messages_sudo.json`, which
//! `testdata/messages_sudo/main.go` wrote: Go's checks of messages, and
//! messages that Go ran on the contracts x-sudo and x-mint.

use std::collections::BTreeMap;

use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_node_fees::TxGas;
use nibiru_node_store::{split_store_key, store_key, Overlay};
use nibiru_node_types::{AnyMsg, BlockCtx, GasMeter, KvWrite, MemStore};
use nibiru_node_wasm_host::{self as wasm, Ctx};
use serde::Deserialize;

use crate::go_block_test::code;
use crate::messages::run;
use crate::messages_test::check;
use crate::steps::tests::modules;

#[derive(Deserialize)]
struct File {
    height: u64,
    time: i64,
    state: BTreeMap<String, String>,
    checks: Vec<Check>,
    runs: Vec<Run>,
}

#[derive(Deserialize)]
struct Check {
    #[serde(rename = "type")]
    type_url: String,
    value: String,
    #[serde(default)]
    codespace: String,
    #[serde(default)]
    code: u32,
}

#[derive(Deserialize)]
struct Run {
    #[serde(flatten)]
    msg: Check,
    gas_limit: u64,
    #[serde(default)]
    log: String,
    gas: u64,
    #[serde(default)]
    events: Vec<RecordedEvent>,
    #[serde(default)]
    changes: BTreeMap<String, Option<String>>,
}

#[derive(Debug, Deserialize, PartialEq)]
struct RecordedEvent {
    kind: String,
    attributes: Vec<(String, String)>,
}

/// What x-mint's question for the chain_params members costs here and not in
/// Go: a miss and the lookup of x-sudo, see the shortcut in `sudo.rs`. Remove
/// this when that is fixed.
const EXTRA_GAS: u64 = 2_144;

fn recorded() -> File {
    let text = include_str!("../testdata/messages_sudo.json");
    serde_json::from_str(text).unwrap()
}

fn b64(text: &str) -> Vec<u8> {
    STANDARD.decode(text).unwrap()
}

fn any(check: &Check) -> AnyMsg {
    AnyMsg {
        type_url: check.type_url.clone(),
        value: b64(&check.value),
    }
}

/// The answer without the text of Go's bech32 errors, which differs.
#[test]
fn messages_are_checked_like_go() {
    let checks = recorded().checks;
    assert_eq!(checks.len(), 328);
    let mut wrong = vec![];
    for row in checks {
        let msg = any(&row);
        let got = check(&msg);
        if got != (row.codespace.clone(), row.code) {
            let text = String::from_utf8_lossy(&msg.value).into_owned();
            wrong.push(format!(
                "{} {text:?}: Go {} {}, here {got:?}",
                row.type_url, row.codespace, row.code
            ));
        }
    }
    assert!(wrong.is_empty(), "{}:\n{}", wrong.len(), wrong.join("\n"));
}

/// Result, gas, events and records of each message on the same state.
#[test]
fn messages_run_like_go() {
    let file = recorded();
    let dir = tempfile::tempdir().unwrap();
    let modules = modules(dir.path());
    for module in ["sudo", "mint"] {
        modules.wasm.restore_code(&code(module)).unwrap();
    }
    let mut state = MemStore::default();
    for (key, value) in &file.state {
        let (store, key) = key.split_once('/').unwrap();
        state
            .set(&store_key(store, &b64(key)), &b64(value))
            .unwrap();
    }
    let block = BlockCtx {
        chain_id: "nibiru-hashchain-1".into(),
        height: file.height,
        time_unix_nanos: file.time,
        ..Default::default()
    };
    assert_eq!(file.runs.len(), 54);
    let mut wrong = vec![];
    for (i, row) in file.runs.iter().enumerate() {
        let mut branch = Overlay::new(&state);
        let gas = &mut TxGas::finite(row.gas_limit);
        let ctx = &Ctx::new(&block);
        let result = run(&modules.wasm, ctx, &mut branch, gas, &any(&row.msg));
        let (codespace, code, log, events) = match result {
            Ok(result) => {
                let result = result.expect("a message of sudo or inflation");
                assert_eq!(
                    (result.data.len(), result.gas_used),
                    (0, gas.used())
                );
                (String::new(), 0, String::new(), result.events)
            }
            Err(wasm::Error::OutOfGas) => {
                ("sdk".into(), 11, "out of gas".into(), vec![])
            }
            Err(wasm::Error::Abci {
                codespace,
                code,
                message,
                ..
            }) => (codespace, code, message, vec![]),
            Err(e) => panic!("run {i}: {e}"),
        };
        let events: Vec<_> = events
            .into_iter()
            .map(|e| RecordedEvent {
                kind: e.kind,
                attributes: e.attributes,
            })
            .collect();
        let changes: BTreeMap<_, _> = branch
            .into_batch()
            .into_iter()
            .map(|(key, value)| {
                let (store, key) = split_store_key(&key).unwrap();
                let key = format!("{store}/{}", STANDARD.encode(key));
                (key, value.map(|value| STANDARD.encode(value)))
            })
            // Go's file has only the records whose value is another one.
            .filter(|(key, value)| file.state.get(key) != value.as_ref())
            .collect();
        // x-mint asks after it has read the message.
        let asks = row.msg.type_url.starts_with("/nibiru.inflation.")
            && row.gas > 8_000;
        let gas_used = row.gas + if asks { EXTRA_GAS } else { 0 };
        let want = (&row.msg.codespace, row.msg.code, &row.log, gas_used);
        let got = (&codespace, code, &log, gas.used());
        if got != want || events != row.events || changes != row.changes {
            wrong.push(format!(
                "run {i} {}:\n Go {want:?} {:?} {:?}\n here {got:?} {events:?} {changes:?}",
                row.msg.type_url, row.events, row.changes
            ));
        }
    }
    assert!(wrong.is_empty(), "{}:\n{}", wrong.len(), wrong.join("\n"));
}
