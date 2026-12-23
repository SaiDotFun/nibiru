//! Replays the `module` part of `testdata/bank.json`: messages through Go's
//! message router and queries through its gRPC router. `BANK_VECTORS` names
//! another file to replay, such as random cases.

use nibiru_node_types::MemStore;
use serde::Deserialize;

use super::*;
use crate::testutil::{self, apply, Changes, JsonEvent};
use crate::TxGas;

#[derive(Deserialize)]
struct File {
    module: Vectors,
}

#[derive(Deserialize)]
struct Vectors {
    initial: Changes,
    messages: Vec<Msg>,
    queries: Vec<Query>,
}

#[derive(Deserialize)]
struct Msg {
    name: String,
    sender: String,
    type_url: String,
    value: String,
    gas_limit: Option<u64>,
    setup: Changes,
    codespace: String,
    code: u32,
    gas: u64,
    events: Vec<JsonEvent>,
    changes: Option<Changes>,
}

#[derive(Deserialize)]
struct Query {
    name: String,
    path: String,
    request: String,
    grpc_code: u32,
    response: String,
}

fn load() -> (MemStore, Vectors) {
    let text = match std::env::var("BANK_VECTORS") {
        Ok(path) => std::fs::read_to_string(path).unwrap(),
        Err(_) => include_str!("../testdata/bank.json").into(),
    };
    let file: File = serde_json::from_str(&text).unwrap();
    let mut state = MemStore::default();
    apply(&mut state, &file.module.initial);
    (state, file.module)
}

#[test]
fn messages_match_go() {
    let (initial, vectors) = load();
    let mut wrong = vec![];
    for m in &vectors.messages {
        let mut before = initial.clone();
        apply(&mut before, &m.setup);
        let mut after = before.clone();
        let mut gas = match m.gas_limit {
            Some(limit) => TxGas::finite(limit),
            None => TxGas::unbounded(u64::MAX),
        };
        let msg = AnyMsg {
            type_url: m.type_url.clone(),
            value: hex::decode(&m.value).unwrap(),
        };
        let result = BankModule::run(&mut after, &mut gas, &m.sender, &msg);
        let status = match &result {
            Ok(_) => (String::new(), 0),
            Err(Error::Abci {
                codespace, code, ..
            }) => (codespace.to_string(), *code),
            // The transaction's caller turns this into a result code.
            Err(Error::Node(types::Error::OutOfGas { .. })) => {
                ("sdk".into(), 11)
            }
            Err(e) => (e.to_string(), u32::MAX),
        };
        let want = (m.codespace.clone(), m.code);
        if (&status, gas.used()) != (&want, m.gas) {
            wrong.push(format!(
                "{}: {status:?} gas {}, want {want:?} gas {}",
                m.name,
                gas.used(),
                m.gas
            ));
        }
        if let (Ok(result), Some(changes)) = (result, &m.changes) {
            let mut state = before;
            apply(&mut state, changes);
            if after.0 != state.0 {
                wrong.push(format!("{}: state differs", m.name));
            }
            if result.events != testutil::events(&m.events) {
                wrong.push(format!("{}: events {:#?}", m.name, result.events));
            }
        }
    }
    assert!(
        wrong.is_empty(),
        "{} differences\n{}",
        wrong.len(),
        wrong.join("\n")
    );
}

#[test]
fn queries_match_go() {
    let (state, vectors) = load();
    let mut wrong = vec![];
    for q in &vectors.queries {
        let data = hex::decode(&q.request).unwrap();
        let answer = match q.path.starts_with("/cosmos.auth.") {
            true => AuthModule::answer(&state, &q.path, &data),
            false => BankModule::answer(&state, &q.path, &data),
        };
        let got = match answer {
            Ok(bytes) => (0, hex::encode(bytes)),
            Err(Error::Abci {
                codespace: "sdk",
                code,
                ..
            }) => (code, String::new()),
            Err(e) => (u32::MAX, e.to_string()),
        };
        // `gRPCErrorToSDKError`; 2 is an error without a gRPC status.
        let code = match q.grpc_code {
            0 => 0,
            2 | 3 | 9 => 18,
            5 => 22,
            16 => 4,
            _ => 6,
        };
        if got != (code, q.response.clone()) {
            wrong.push(format!(
                "{}: got {got:?}\n    want {code} {}",
                q.name, q.response
            ));
        }
    }
    assert!(
        wrong.is_empty(),
        "{} differences\n{}",
        wrong.len(),
        wrong.join("\n")
    );
}

#[test]
fn only_the_signer_can_spend() {
    let (state, vectors) = load();
    let send = &vectors.messages[0];
    let msg = AnyMsg {
        type_url: send.type_url.clone(),
        value: hex::decode(&send.value).unwrap(),
    };
    let other = crate::bech32_address(&[0x12; 20]);
    let mut gas = TxGas::unbounded(u64::MAX);
    let err =
        BankModule::run(&mut state.clone(), &mut gas, &other, &msg).unwrap_err();
    assert!(matches!(err, Error::Abci { code: 4, .. }), "{err}");
}
