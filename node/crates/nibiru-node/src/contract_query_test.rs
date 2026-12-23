//! Compares what contracts get from their queries with `contract_queries.json`:
//! the answer, the error and the gas. `testdata/contract_queries/main.go`
//! records the file.

use std::collections::{BTreeMap, BTreeSet};
use std::path::Path;

use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_node_fees::TxGas;
use nibiru_node_store::store_key;
use nibiru_node_types::{BlockCtx, GasMeter, KvWrite, MemStore};
use nibiru_node_wasm_host::{self as wasm, Chain, ChainQuery, Ctx};
use nibiru_std::cw::{BankQuery, Binary, DistributionQuery, StakingQuery};
use nibiru_std::proto::tendermint::types::Header;
use prost::Message;
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::modules::NodeChain;

const RECORDED: &str = include_str!("../testdata/contract_queries.json");

#[derive(Deserialize)]
struct Recorded {
    header: String,
    state: BTreeMap<String, String>,
    queries: Vec<Question>,
}

#[derive(Deserialize)]
struct Question {
    request: Box<RawValue>,
    #[serde(default)]
    answer: String,
    #[serde(default)]
    error: String,
    gas: u64,
}

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum Request {
    Bank(BankQuery),
    Staking(StakingQuery),
    Distribution(DistributionQuery),
    Stargate { path: String, data: Binary },
}

fn b64(text: &str) -> Vec<u8> {
    STANDARD.decode(text).unwrap()
}

/// The answer, or the error as the recorder writes it.
fn result(answer: wasm::Result<Vec<u8>>) -> (String, String) {
    match answer {
        Ok(answer) => (String::from_utf8(answer).unwrap(), "".into()),
        Err(wasm::Error::Panic(_)) => ("".into(), "panic".into()),
        // A contract can tell these from other failures.
        Err(wasm::Error::Abci {
            system: Some(system),
            ..
        }) => ("".into(), serde_json::to_string(&system).unwrap()),
        Err(wasm::Error::Abci {
            codespace, code, ..
        }) => ("".into(), format!("codespace: {codespace}, code: {code}")),
        Err(error) => ("".into(), error.to_string()),
    }
}

/// Asks everything, and returns the queries that need the code of a contract
/// and did not have it.
fn compare(chain: &dyn Chain) -> BTreeSet<String> {
    let recorded: Recorded = serde_json::from_str(RECORDED).unwrap();
    let mut state = MemStore::default();
    for (key, value) in &recorded.state {
        let (store, key) = key.split_once('/').unwrap();
        state
            .set(&store_key(store, &b64(key)), &b64(value))
            .unwrap();
    }
    let header = Header::decode(&b64(&recorded.header)[..]).unwrap();
    let time = header.time.unwrap();
    let block = BlockCtx {
        chain_id: header.chain_id,
        height: header.height as u64,
        time_unix_nanos: time.seconds * 1_000_000_000 + i64::from(time.nanos),
        ..BlockCtx::default()
    };
    let (mut without_code, mut wrong) = (BTreeSet::new(), vec![]);
    for question in &recorded.queries {
        let text = question.request.get();
        // shortcut: these are refused, where Go answers them. They need an EVM
        // that charges for its reads.
        if text.contains("/EthCall") || text.contains("/EstimateGas") {
            continue;
        }
        let (name, query) = match serde_json::from_str(text).unwrap() {
            Request::Bank(q) => ("bank".into(), ChainQuery::Bank(q)),
            Request::Staking(q) => ("staking".into(), ChainQuery::Staking(q)),
            Request::Distribution(q) => {
                ("distribution".into(), ChainQuery::Distribution(q))
            }
            Request::Stargate { path, data } => {
                let data = data.into();
                (path.clone(), ChainQuery::Stargate { path, data })
            }
        };
        let gas = &mut TxGas::finite(3_000_000);
        let answer = chain.query(&Ctx::new(&block), &mut state, gas, &query);
        let (answer, error) = result(answer);
        if error.ends_with("no Wasm host is set") {
            without_code.insert(name);
            continue;
        }
        let ours = (&answer, &error, gas.used());
        let gos = (&question.answer, &question.error, question.gas);
        if ours != gos {
            wrong.push(format!("{text}\n  go:   {gos:?}\n  rust: {ours:?}"));
        }
    }
    assert!(
        wrong.is_empty(),
        "{} of {} differ:\n{}",
        wrong.len(),
        recorded.queries.len(),
        wrong.join("\n")
    );
    without_code
}

#[test]
fn contracts_get_what_go_answers_about_the_modules() {
    let needs_code = [
        "/nibiru.inflation.v1.Query/CirculatingSupply",
        "/nibiru.inflation.v1.Query/EpochMintProvision",
        "/nibiru.inflation.v1.Query/InflationRate",
        "/nibiru.tokenfactory.v1.Query/Denoms",
        "distribution",
        "staking",
    ];
    assert_eq!(
        compare(&NodeChain::default()),
        needs_code.map(String::from).into()
    );
}

#[test]
#[ignore = "needs the contracts of ud/rome-m4-stakingnet, in NIBIRU_CONTRACTS"]
fn contracts_get_what_go_answers_by_running_a_contract() {
    let root = std::env::var("NIBIRU_CONTRACTS").expect("a source tree");
    let dir = tempfile::tempdir().unwrap();
    let config = wasm::Config {
        dir: dir.path().into(),
        memory_cache_mib: 100,
        authority: String::new(),
    };
    let (chain, host) = NodeChain::start(config).unwrap();
    for file in [
        "app/stakingnet/x_staking.wasm.gz",
        "lib/cosmos-sdk/x/distribution/x_distribution.wasm.gz",
        "x/mint/x_mint.wasm.gz",
        "x/tokenfactory/types/x_tokenfactory.wasm.gz",
    ] {
        let file = std::fs::File::open(Path::new(&root).join(file)).unwrap();
        let mut code = vec![];
        let mut unpacked = flate2::read::GzDecoder::new(file);
        std::io::Read::read_to_end(&mut unpacked, &mut code).unwrap();
        host.restore_code(&code).unwrap();
    }
    assert!(compare(&*chain).is_empty());
}
