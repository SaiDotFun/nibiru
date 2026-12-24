//! Runs `testdata/block.json`, a block that the Go node ran, from the same
//! state, and compares every result and every record.

use std::collections::BTreeMap;
use std::io::Read;
use std::path::{Path, PathBuf};

use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_bft_proto::types::Header;
use nibiru_node_abci::{abci::*, Application};
use nibiru_node_fees::TxGas;
use nibiru_node_store::{split_store_key, store_key, FlatStore};
use nibiru_node_types::{
    AnyMsg, Batch, BlockCtx, GasMeter, KvRead, KvWrite, MemStore, StateStore,
};
use nibiru_node_wasm_host::{self as wasm, Chain, ChainQuery, Ctx};
use nibiru_std::cw::{BankQuery, Binary};
use nibiru_std::proto::cosmos::base::abci::v1beta1::TxMsgData;
use nibiru_std::proto::eth::evm::{EthCallRequest, MsgEthereumTxResponse};
use prost::Message;
use serde::Deserialize;
use serde_json::value::RawValue;
use sha2::{Digest, Sha256};

use crate::modules::{Modules, NodeChain};
use crate::{genesis, Config, NodeApp, STORES};

#[derive(Deserialize)]
struct File {
    header: String,
    state: BTreeMap<String, String>,
    txs: Vec<Tx>,
    changes: BTreeMap<String, Option<String>>,
    /// The events and validator updates of Go's EndBlock.
    end: String,
    #[serde(default)]
    evm_genesis: String,
    #[serde(default)]
    evm_records: BTreeMap<String, String>,
    #[serde(default)]
    queries: Vec<Query>,
    /// Transactions for the next block that call the Wasm precompile.
    #[serde(default)]
    wasm_calls: Vec<String>,
    /// Queries of contracts, on the state before the block.
    #[serde(default)]
    contract_queries: Vec<ContractQuery>,
    #[serde(default)]
    upgrades: Vec<UpgradeMessage>,
    /// The Wasm section that Go exports from the state before the block, with
    /// a role for one contract. The test adds the codes' bytes.
    #[serde(default)]
    wasm_genesis: String,
    /// The records of that role.
    #[serde(default)]
    role_records: BTreeMap<String, String>,
}

#[derive(Deserialize)]
struct ContractQuery {
    request: Box<RawValue>,
    #[serde(default)]
    answer: String,
    #[serde(default)]
    error: String,
    gas: u64,
}

/// A request in the JSON of `cosmwasm_std::QueryRequest`.
#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum Request {
    Bank(BankQuery),
    Stargate { path: String, data: Binary },
}

/// A query of the state after the block.
#[derive(Deserialize)]
struct Query {
    name: String,
    path: String,
    data: String,
    result: String,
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
    unzipped(&format!("x/{module}/x_{module}.wasm.gz"))
}

fn unzipped(path: &str) -> Vec<u8> {
    let file = std::fs::File::open(repo().join(path));
    let mut code = vec![];
    flate2::read::GzDecoder::new(file.unwrap())
        .read_to_end(&mut code)
        .unwrap();
    code
}

/// What consensus adds in Go to the events that the app's EndBlock returned.
fn with_mode(mut events: Vec<Event>) -> Vec<Event> {
    for event in &mut events {
        event.attributes.push(EventAttribute {
            key: "mode".into(),
            value: "EndBlock".into(),
            index: false,
        });
    }
    events
}

/// Runs the recorded block on a node with the recorded state, and compares the
/// end events, every result and every record.
fn replay(dir: &Path, file: &File) -> NodeApp {
    let header = Header::decode(&b64(&file.header)[..]).unwrap();
    let header_record = store_key("staking", b"\x502");

    // Go wrote the header record before the transactions. This node must write
    // the same one itself.
    let mut expected: BTreeMap<_, _> = file
        .state
        .iter()
        .map(|(k, v)| (state_key(k), b64(v)))
        .collect();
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

    let store = FlatStore::open(dir.join("state"), &STORES).unwrap();
    store.commit(1, start).unwrap();
    let hackatom =
        std::fs::read(repo().join("x/wasm/testdata/hackatom.wasm")).unwrap();
    let oracle = std::fs::read(repo().join("x/oracle/x_oracle.wasm")).unwrap();
    let registry = unzipped("evm/evmtest/testdata/wasm_20_registry.wasm.gz");
    // Every block asks the second for a due upgrade and the third for the
    // consensus parameters.
    let codes = [
        hackatom,
        code("upgrade"),
        code("consensus"),
        oracle,
        registry,
    ];
    let config = Config {
        wasm_dir: dir.join("wasm"),
        min_gas_prices: vec![],
    };
    let app = NodeApp::from_any_store(store, config, &codes).unwrap();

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
    if block.events != with_mode(end.events.clone()) {
        wrong.push(format!(
            "end events:\n  got  {:?}\n  want {:?}",
            block.events, end.events
        ));
    }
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
        // Go sets the wanted gas together with the transaction's meter. Without
        // one it reports what the block's own meter counted so far, and as
        // wanted gas either 0 or, from the ante handler, that meter's missing
        // limit, which reads as -1.
        if want.gas_wanted <= 0 {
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
    app
}

#[test]
fn a_block_gives_the_results_and_records_of_the_go_node() {
    let mut file = recorded();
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
    let dir = tempfile::tempdir().unwrap();
    let app = replay(dir.path(), &file);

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

fn recorded_evm() -> File {
    serde_json::from_str(include_str!("../testdata/evm_block.json")).unwrap()
}

#[test]
fn a_block_of_ethereum_transactions_gives_what_the_go_node_gives() {
    let file = recorded_evm();
    let dir = tempfile::tempdir().unwrap();
    let app = replay(dir.path(), &file);

    let mut wrong = vec![];
    for query in &file.queries {
        let want = ResponseQuery::decode(&b64(&query.result)[..]).unwrap();
        let got = app
            .query(RequestQuery {
                path: query.path.clone(),
                data: b64(&query.data).into(),
                ..Default::default()
            })
            .unwrap();
        let same = (got.code, &got.codespace, &got.value)
            == (want.code, &want.codespace, &want.value);
        if !same {
            wrong.push(format!(
                "{}:\n  got  {got:?}\n  want {want:?}",
                query.name
            ));
        } else if got.log != want.log {
            // The text is for people, so it may differ.
            println!("{}:\n  {}\n  {}", query.name, got.log, want.log);
        }
    }
    let count = wrong.len();
    assert!(
        wrong.is_empty(),
        "{count} differences\n{}",
        wrong.join("\n")
    );
}

#[test]
fn aliases_and_evm_parameters_are_what_the_go_node_gives() {
    let file =
        serde_json::from_str(include_str!("../testdata/alias_block.json"));
    replay(tempfile::tempdir().unwrap().path(), &file.unwrap());
}

/// Whatever a client sends is an answer with a code. An `Err` would stop the
/// node.
#[test]
fn invalid_ethereum_transactions_and_queries_get_a_code() {
    let file = recorded_evm();
    let dir = tempfile::tempdir().unwrap();
    let app = replay(dir.path(), &file);
    let good = b64(&file.txs[0].tx);
    let mut signature = good.clone();
    let hash = signature.windows(2).position(|w| w == b"0x").unwrap();
    signature[hash + 2] ^= 1;
    let invalid: Vec<bytes::Bytes> = vec![
        vec![].into(),
        vec![0xff; 40].into(),
        good[..good.len() / 2].to_vec().into(),
        signature.into(), // The hash is not the transaction's.
        good.into(),      // Its nonce is used.
    ];
    for tx in &invalid {
        for r#type in [CheckTxType::New, CheckTxType::Recheck] {
            let request = RequestCheckTx {
                tx: tx.clone(),
                r#type: r#type as i32,
            };
            assert_ne!(app.check_tx(request).unwrap().code, 0);
        }
        assert_ne!(app.simulate(tx).unwrap().code, 0);
    }
    let header = Header {
        height: 3,
        ..Header::decode(&b64(&file.header)[..]).unwrap()
    };
    let block = app
        .finalize_block(RequestFinalizeBlock {
            txs: invalid,
            height: 3,
            time: header.time.clone(),
            header: Some(header),
            ..Default::default()
        })
        .unwrap();
    assert!(block.tx_results.iter().all(|r| r.code != 0));

    for method in ["EthCall", "EstimateGas", "EthAccount", "Storage", "None"] {
        let request = RequestQuery {
            path: format!("/eth.evm.v1.Query/{method}"),
            data: vec![0xff; 3].into(),
            ..Default::default()
        };
        assert_ne!(app.query(request).unwrap().code, 0, "{method}");
    }
}

/// No call of a client may stop the node, not even one that it cannot run. The
/// second transaction ignores that its call failed.
#[test]
fn a_call_of_a_missing_precompile_fails_with_a_result() {
    let file = recorded_evm();
    let dir = tempfile::tempdir().unwrap();
    let app = replay(dir.path(), &file);
    let header = Header {
        height: 3,
        ..Header::decode(&b64(&file.header)[..]).unwrap()
    };
    let [missing] = crate::UNPORTED_PRECOMPILES;
    let text = format!("no precompile {missing} in this node");
    let vm_error = |tx: &str| {
        let block = app
            .finalize_block(RequestFinalizeBlock {
                txs: vec![b64(tx).into()],
                height: 3,
                time: header.time.clone(),
                header: Some(header.clone()),
                ..Default::default()
            })
            .unwrap();
        let [result] = &block.tx_results[..] else {
            panic!("{} results", block.tx_results.len())
        };
        assert_eq!(result.code, 0, "{}", result.log);
        let data = TxMsgData::decode(&result.data[..]).unwrap();
        let answer = &data.msg_responses[0].value[..];
        MsgEthereumTxResponse::decode(answer).unwrap().vm_error
    };
    let [direct, hidden] = &file.wasm_calls[..] else {
        panic!("{} calls", file.wasm_calls.len())
    };
    // Neither block is committed, so both run on the same state.
    assert_eq!(vm_error(hidden), "");
    assert!(vm_error(direct).contains(&text));
    app.commit(RequestCommit {}).unwrap();
    assert_eq!(app.store().height(), 3);

    let request = EthCallRequest {
        args: format!(r#"{{"to":"{missing}"}}"#).into(),
        gas_cap: 1_000_000,
        ..Default::default()
    };
    let answer = app
        .query(RequestQuery {
            path: "/eth.evm.v1.Query/EthCall".into(),
            data: request.encode_to_vec().into(),
            ..Default::default()
        })
        .unwrap();
    let answer = MsgEthereumTxResponse::decode(&answer.value[..]).unwrap();
    assert!(answer.vm_error.contains(&text), "{}", answer.vm_error);
}

/// Contracts get Go's answers and errors, and pay Go's gas.
#[test]
fn contracts_get_the_answers_of_the_go_node() {
    let mut state = MemStore::default();
    for (key, value) in recorded_state() {
        state.set(&key, &value).unwrap();
    }
    let block = BlockCtx::default();
    // Go answers these too. They are not ported yet.
    let missing = [
        "/cosmos.bank.v1beta1.Query/Params",
        "/cosmos.auth.v1beta1.Query/Params",
        "/cosmos.bank.v1beta1.Query/DenomMetadata",
    ];
    let mut wrong = vec![];
    let queries = recorded().contract_queries;
    assert!(!queries.is_empty());
    for query in &queries {
        if missing
            .iter()
            .any(|path| query.request.get().contains(path))
        {
            continue;
        }
        let request = match serde_json::from_str(query.request.get()).unwrap() {
            Request::Bank(query) => ChainQuery::Bank(query),
            Request::Stargate { path, data } => ChainQuery::Stargate {
                path,
                data: data.into(),
            },
        };
        let gas = &mut TxGas::finite(1_000_000);
        let ctx = &Ctx::new(&block);
        let (answer, error) =
            match NodeChain::default().query(ctx, &mut state, gas, &request) {
                Ok(answer) => (String::from_utf8(answer).unwrap(), "".into()),
                Err(wasm::Error::Panic(_)) => ("".into(), "panic".into()),
                Err(wasm::Error::Abci {
                    system: Some(system),
                    ..
                }) => ("".into(), serde_json::to_string(&system).unwrap()),
                Err(wasm::Error::Abci {
                    codespace, code, ..
                }) => {
                    let text = format!("codespace: {codespace}, code: {code}");
                    ("".into(), text)
                }
                Err(error) => ("".into(), error.to_string()),
            };
        let ours = (&answer, &error, gas.used());
        let gos = (&query.answer, &query.error, query.gas);
        if ours != gos {
            wrong.push(format!(
                "{}\n  go:   {gos:?}\n  rust: {ours:?}",
                query.request
            ));
        }
    }
    assert!(
        wrong.is_empty(),
        "{} of {}:\n{}",
        wrong.len(),
        queries.len(),
        wrong.join("\n")
    );
}

#[derive(Deserialize)]
struct UpgradeMessage {
    msg: String,
    #[serde(default)]
    error: String,
    gas: u64,
    events: Vec<Vec<String>>,
    changes: BTreeMap<String, Option<String>>,
}

#[test]
fn governance_schedules_and_cancels_upgrades_like_the_go_node() {
    let file = recorded();
    let before = recorded_state();
    let dir = tempfile::tempdir().unwrap();
    let modules = crate::steps::tests::modules(dir.path());
    modules.wasm.restore_code(&code("upgrade")).unwrap();
    let mut state = MemStore::default();
    for (key, value) in &before {
        state.set(key, value).unwrap();
    }
    // An earlier failure to select a height, which each request clears.
    state.set(&store_key("upgrade", &[5]), b"{}").unwrap();

    let header = Header::decode(&b64(&file.header)[..]).unwrap();
    let block = crate::block::block_ctx(&header).unwrap();
    assert!(!file.upgrades.is_empty());
    for (i, want) in file.upgrades.iter().enumerate() {
        let any = prost_types::Any::decode(&b64(&want.msg)[..]).unwrap();
        let msg = AnyMsg {
            type_url: any.type_url,
            value: any.value,
        };
        let gas = &mut TxGas::finite(10_000_000);
        let result = crate::messages::run(
            &modules.wasm,
            &Ctx::new(&block),
            &mut state,
            gas,
            &msg,
        );
        match result {
            Ok(done) => {
                let events = done.unwrap().events.into_iter().map(|event| {
                    let attributes = event.attributes.into_iter();
                    let texts = attributes.flat_map(|(k, v)| [k, v]);
                    [event.kind].into_iter().chain(texts).collect::<Vec<_>>()
                });
                assert_eq!(events.collect::<Vec<_>>(), want.events, "{i}");
                assert_eq!(want.error, "", "{i}");
                assert_eq!(gas.used(), want.gas, "{i}");
            }
            Err(
                ref e @ wasm::Error::Abci {
                    ref codespace,
                    code,
                    ..
                },
            ) => {
                let error = format!("{codespace}/{code}: {e}");
                assert_eq!(error, want.error, "{i}");
            }
            Err(error) => panic!("{i}: {error}, Go: {}", want.error),
        }
        let mut records = before.clone();
        for (key, value) in &want.changes {
            match value {
                Some(value) => records.insert(state_key(key), b64(value)),
                None => records.remove(&state_key(key)),
            };
        }
        let ours = state.range(None, None, false).unwrap();
        let ours: BTreeMap<_, _> = ours.map(|r| r.unwrap()).collect();
        assert!(ours == records, "{i}: other records than Go's");
    }
}

/// Also the contracts with their storage, and the mappings with their indexes.
#[test]
fn the_evm_section_of_a_go_genesis_restores_every_record() {
    let file = recorded_evm();
    let dir = tempfile::tempdir().unwrap();
    let modules = crate::steps::tests::modules(dir.path());
    let mut state = MemStore::default();
    // The accounts of the contracts come with the auth section.
    let changes = file.changes.iter();
    let changes = changes.filter_map(|(k, v)| Some((k, v.as_ref()?)));
    for (key, value) in file.state.iter().chain(changes) {
        if key.starts_with("acc/") {
            state.set(&state_key(key), &b64(value)).unwrap();
        }
    }
    let accounts = state.range(None, None, false).unwrap().count();
    let sections = format!("{{\"evm\":{}}}", file.evm_genesis);
    genesis::init(&mut state, &modules.wasm, &sections).unwrap();

    let records = state.range(None, None, false).unwrap().map(|r| r.unwrap());
    let (evm, rest): (BTreeMap<_, _>, BTreeMap<_, _>) =
        records.partition(|(key, _)| split_store_key(key).unwrap().0 == "evm");
    assert_eq!(rest.len(), accounts, "no other record");
    let slots = store_key("evm", &[2]);
    let genesis = file.evm_genesis.to_lowercase();
    let exported = |key: &[u8]| match key.strip_prefix(&slots[..]) {
        // Go leaves out the storage of a contract without code.
        Some(slot) => genesis.contains(&hex::encode(&slot[..20])),
        // And the wei that the open block moved.
        None => !key.starts_with(&store_key("evm", &[8])),
    };
    let want: BTreeMap<_, _> = file
        .evm_records
        .iter()
        .map(|(k, v)| (state_key(k), b64(v)))
        .filter(|(key, _)| exported(key))
        .collect();
    assert!(want.keys().any(|key| key.starts_with(&slots)));
    assert!(evm == want, "{} records, Go has {}", evm.len(), want.len());

    // A contract without its account is refused.
    let error =
        genesis::init(&mut MemStore::default(), &modules.wasm, &sections)
            .unwrap_err()
            .to_string();
    assert!(error.contains("no account"), "{error}");
}

/// The import writes the records that the Go node had when it exported them.
#[test]
fn the_wasm_section_of_a_go_genesis_restores_every_record() {
    let file = recorded();
    let read = |path| std::fs::read(repo().join(path)).unwrap();
    let codes = [
        read("x/wasm/testdata/hackatom.wasm"),
        code("upgrade"),
        code("consensus"),
    ];
    let mut genesis = file.wasm_genesis;
    // The codes have no bytes in the file. Their hashes say which is which.
    for code in &codes {
        let hash = STANDARD.encode(Sha256::digest(code));
        let at = genesis.find(&hash).expect("a code of this chain");
        let bytes = format!("\"code_bytes\":\"{}\"", STANDARD.encode(code));
        let rest = genesis.split_off(at);
        genesis += &rest.replacen("\"code_bytes\":null", &bytes, 1);
    }

    let dir = tempfile::tempdir().unwrap();
    let config = wasm::Config {
        dir: dir.path().into(),
        memory_cache_mib: 100,
        authority: "".into(),
    };
    let modules = Modules::new(config, vec![]).unwrap();
    let mut state = MemStore::default();
    let sections = format!("{{\"wasm\":{genesis}}}");
    genesis::init(&mut state, &modules.wasm, &sections).unwrap();

    let mut want: BTreeMap<_, _> = recorded_state()
        .into_iter()
        .filter(|(key, _)| split_store_key(key).unwrap().0 == "wasm")
        .collect();
    for (key, value) in &file.role_records {
        want.insert(state_key(key), b64(value));
    }
    // An export leaves out the block's transaction counter.
    want.remove(&wasm::keys::tx_counter());
    let got: BTreeMap<_, _> = state
        .range(None, None, false)
        .unwrap()
        .map(Result::unwrap)
        .collect();
    let names = |m: &BTreeMap<Vec<u8>, Vec<u8>>,
                 other: &BTreeMap<Vec<u8>, Vec<u8>>| {
        let differ = m.iter().filter(|(k, v)| other.get(*k) != Some(v));
        differ.map(|(k, _)| name(k)).collect::<Vec<_>>()
    };
    assert_eq!(names(&want, &got), Vec::<String>::new(), "of Go");
    assert_eq!(names(&got, &want), Vec::<String>::new(), "of Rust");

    // A second import must not write over the first.
    let again = genesis::init(&mut state, &modules.wasm, &sections).unwrap_err();
    assert!(again.to_string().contains("duplicate record"), "{again}");
}

#[derive(Deserialize)]
struct Halt {
    /// Go's records at height 1.
    state: BTreeMap<String, String>,
    /// The header of the block that needs the upgrade.
    next: String,
    halts: HaltChain,
    cancelled: HaltChain,
}

#[derive(Deserialize)]
struct HaltChain {
    /// The records at height 1 that are others than in `state`.
    start: BTreeMap<String, Option<String>>,
    blocks: Vec<HaltBlock>,
    #[serde(default)]
    error: String,
}

#[derive(Deserialize)]
struct HaltBlock {
    header: String,
    changes: BTreeMap<String, Option<String>>,
}

#[test]
fn a_node_without_the_upgrade_stops_where_the_go_node_stops() {
    let file = include_str!("../testdata/halt.json");
    let file: Halt = serde_json::from_str(file).unwrap();
    // This node writes no record for IBC's localhost client.
    let localhost = store_key("ibc", b"clients/09-localhost/clientState");
    let update = |records: &mut BTreeMap<Vec<u8>, Vec<u8>>,
                  changes: &BTreeMap<String, Option<String>>| {
        for (key, value) in changes {
            match value {
                Some(value) => records.insert(state_key(key), b64(value)),
                None => records.remove(&state_key(key)),
            };
        }
        records.remove(&localhost);
    };
    let records = |app: &NodeApp| -> BTreeMap<_, _> {
        let view = app.store().latest().unwrap();
        let rows = view.range(None, None, false).unwrap();
        rows.map(Result::unwrap).collect()
    };
    let block = |header: &str| {
        let header = Header::decode(&b64(header)[..]).unwrap();
        RequestFinalizeBlock {
            height: header.height,
            time: header.time.clone(),
            header: Some(header),
            ..Default::default()
        }
    };

    for chain in [&file.halts, &file.cancelled] {
        let mut want: BTreeMap<_, _> = file
            .state
            .iter()
            .map(|(k, v)| (state_key(k), b64(v)))
            .collect();
        update(&mut want, &chain.start);
        let dir = tempfile::tempdir().unwrap();
        let start = want.iter().map(|(k, v)| (k.clone(), Some(v.clone())));
        let start: Batch = start.collect();
        let open = |codes: &[Vec<u8>]| {
            let store =
                FlatStore::open(dir.path().join("state"), &STORES).unwrap();
            if store.height() == 0 {
                store.commit(1, start.clone()).unwrap();
            }
            let config = Config {
                wasm_dir: dir.path().join("wasm"),
                min_gas_prices: vec![],
            };
            NodeApp::from_any_store(store, config, codes).unwrap()
        };
        let mut app = open(&[code("upgrade"), code("consensus")]);
        for (i, b) in chain.blocks.iter().enumerate() {
            app.finalize_block(block(&b.header)).unwrap();
            app.commit(RequestCommit {}).unwrap();
            update(&mut want, &b.changes);
            assert!(records(&app) == want, "block {}", i + 2);
        }
        if chain.error.is_empty() {
            assert_eq!(chain.blocks.last().unwrap().header, file.next);
            continue;
        }
        for _ in 0..2 {
            let before = app.info(Default::default()).unwrap();
            let error = app.finalize_block(block(&file.next)).unwrap_err();
            assert!(error.to_string().ends_with(&chain.error), "{error}");
            assert!(app.commit(RequestCommit {}).is_err());
            assert_eq!(app.info(Default::default()).unwrap(), before);
            assert!(records(&app) == want, "a stopped block wrote records");
            drop(app);
            app = open(&[]);
        }
    }
}
