//! Runs `testdata/block.json`, a block that the Go node ran, from the same
//! state, and compares every result and every record.

use std::collections::BTreeMap;
use std::io::Read;
use std::path::{Path, PathBuf};

use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_bft_proto::types::Header;
use nibiru_node_abci::{abci::*, Application};
use nibiru_node_store::{split_store_key, store_key, FlatStore};
use nibiru_node_types::{Batch, KvRead, StateStore};
use prost::Message;
use serde::Deserialize;

use crate::{Config, NodeApp, STORES};

#[derive(Deserialize)]
struct File {
    header: String,
    state: BTreeMap<String, String>,
    txs: Vec<Tx>,
    changes: BTreeMap<String, Option<String>>,
    /// The events and validator updates of Go's EndBlock.
    end: String,
}

#[derive(Deserialize)]
struct Tx {
    name: String,
    tx: String,
    result: String,
}

/// Transactions that fail before they have a gas meter. Go reports the gas of
/// the block's hooks for them and this node reports 0, which is intended.
const WITHOUT_METER: [&str; 3] = [
    "not a transaction",
    "no messages",
    "a wasm message with a bad address",
];

fn b64(text: &str) -> Vec<u8> {
    STANDARD.decode(text).unwrap()
}

fn result(tx: &Tx) -> ExecTxResult {
    ExecTxResult::decode(&b64(&tx.result)[..]).unwrap()
}

fn state_key(text: &str) -> Vec<u8> {
    let (store, key) = text.split_once('/').unwrap();
    store_key(store, &b64(key))
}

/// A record's key as the file writes it.
fn name(state_key: &[u8]) -> String {
    let (store, key) = split_store_key(state_key).unwrap();
    format!("{store}/{}", STANDARD.encode(key))
}

fn recorded() -> File {
    serde_json::from_str(include_str!("../testdata/block.json")).unwrap()
}

/// The state of the Go node before the block.
pub(crate) fn recorded_state() -> BTreeMap<Vec<u8>, Vec<u8>> {
    let records = recorded().state;
    records
        .iter()
        .map(|(k, v)| (state_key(k), b64(v)))
        .collect()
}

fn repo() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("../../..")
}

/// The committed contract of a Go module.
pub(crate) fn code(module: &str) -> Vec<u8> {
    let path = format!("x/{module}/x_{module}.wasm.gz");
    let file = std::fs::File::open(repo().join(path));
    let mut code = vec![];
    flate2::read::GzDecoder::new(file.unwrap())
        .read_to_end(&mut code)
        .unwrap();
    code
}

#[test]
fn a_block_gives_the_results_and_records_of_the_go_node() {
    let mut file = recorded();
    let header = Header::decode(&b64(&file.header)[..]).unwrap();
    let header_record = store_key("staking", b"\x502");

    // Go wrote the header record before the transactions. This node must write
    // the same one itself.
    let mut expected = recorded_state();
    let mut start: Batch = expected
        .iter()
        .map(|(k, v)| (k.clone(), Some(v.clone())))
        .collect();
    assert!(start.remove(&header_record).is_some());
    for (key, value) in &file.changes {
        match value {
            Some(value) => expected.insert(state_key(key), b64(value)),
            None => expected.remove(&state_key(key)),
        };
    }

    let dir = tempfile::tempdir().unwrap();
    let store = FlatStore::open(dir.path().join("state"), &STORES).unwrap();
    store.commit(1, start).unwrap();
    let hackatom =
        std::fs::read(repo().join("x/wasm/testdata/hackatom.wasm")).unwrap();
    // The first step of every block asks this contract for a due upgrade.
    let upgrade = code("upgrade");
    let config = Config {
        wasm_dir: dir.path().join("wasm"),
        min_gas_prices: vec![],
    };
    let app = NodeApp::from_store(store, config, &[hackatom, upgrade]).unwrap();

    let without_meter: Vec<_> = file
        .txs
        .iter()
        .filter(|tx| {
            // Go sets the wanted gas together with the transaction's meter.
            let want = result(tx);
            assert!(want.gas_wanted > 0 || want.code != 0, "{}", tx.name);
            want.gas_wanted == 0
        })
        .map(|tx| tx.name.as_str())
        .collect();
    assert_eq!(without_meter, WITHOUT_METER);
    // Go refuses this one without writing anything, so its other results and
    // records are the same without it. This node takes the fee first.
    let unchecked = file.txs.pop().unwrap();
    assert_eq!(unchecked.name, WITHOUT_METER[2]);

    let request = RequestFinalizeBlock {
        txs: file.txs.iter().map(|tx| b64(&tx.tx).into()).collect(),
        height: header.height,
        time: header.time.clone(),
        header: Some(header),
        ..Default::default()
    };
    let block = app.finalize_block(request).unwrap();
    app.commit(RequestCommit {}).unwrap();

    let mut wrong = vec![];
    let end = ResponseFinalizeBlock::decode(&b64(&file.end)[..]).unwrap();
    // The EVM writes this event, and this node does not have it yet.
    let kinds: Vec<_> = end.events.iter().map(|e| e.r#type.as_str()).collect();
    assert_eq!(kinds, ["eth.evm.v1.EventBlockBloom"]);
    assert_eq!(block.events, []);
    assert_eq!(block.validator_updates, end.validator_updates);
    assert!(!file.txs.is_empty());
    assert_eq!(block.tx_results.len(), file.txs.len());
    for (tx, got) in file.txs.iter().zip(&block.tx_results) {
        let mut want = result(tx);
        let mut got = got.clone();
        if want.code != 0 {
            // The text of a failure is not part of consensus.
            got.log.clone_from(&want.log);
        }
        // Go sets the wanted gas together with the transaction's meter.
        if want.gas_wanted == 0 {
            want.gas_used = 0;
        }
        if got != want {
            wrong.push(format!("{}:\n  got  {got:?}\n  want {want:?}", tx.name));
        }
    }
    let view = app.store().latest().unwrap();
    let got: BTreeMap<_, _> = view
        .range(None, None, false)
        .unwrap()
        .map(Result::unwrap)
        .collect();
    for key in got
        .keys()
        .chain(expected.keys())
        .collect::<std::collections::BTreeSet<_>>()
    {
        let (got, want) = (got.get(key), expected.get(key));
        if got != want {
            let text = |v: Option<&Vec<u8>>| {
                v.map(|v| String::from_utf8_lossy(v).into_owned())
            };
            wrong.push(format!(
                "{}:\n  got  {:?}\n  want {:?}",
                name(key),
                text(got),
                text(want)
            ));
        }
    }
    assert!(
        wrong.is_empty(),
        "{} differences\n{}",
        wrong.len(),
        wrong.join("\n")
    );

    let check = RequestCheckTx {
        tx: b64(&unchecked.tx).into(),
        ..Default::default()
    };
    assert_eq!(
        app.check_tx(check).unwrap().code,
        0,
        "invalid Wasm messages are refused now: compare this one as well"
    );
}
