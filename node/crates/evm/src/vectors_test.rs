//! Replays messages recorded from the Go keeper (`govectors/`) and compares
//! gas, errors, return data, logs, events, and every changed record.

use crate::{
    transact, BlockConfig, FunToken, Instantiate, Message, OraclePrecompile,
    Precompile, WasmContracts, WasmError, WasmState,
};
use nibiru_node_fees::{Coin, NativeBank};
use nibiru_node_store::apply;
use nibiru_node_types::{Batch, BlockCtx, KvRead, MemStore};
use revm::primitives::{hex, keccak256, Address, Bytes, B256, U256};
use serde::Deserialize;
use std::cell::RefCell;
use std::collections::{BTreeMap, VecDeque};

pub(crate) type Records = BTreeMap<String, Option<String>>;

#[derive(Deserialize)]
pub(crate) struct File {
    pub block: Block,
    state: Records,
    txs: Vec<Tx>,
    limit_abi: bool,
    /// Contracts stored before the first transaction, from the repo's root.
    #[serde(default)]
    pub wasm_files: Vec<String>,
}

#[derive(Deserialize)]
pub(crate) struct Block {
    height: u64,
    time_nanos: i64,
    chain_id: String,
    evm_chain_id: u64,
    coinbase: String,
    gas_limit: u64,
    base_fee: u64,
    last_commit_hash: String,
    prevrandao: String,
}

impl Block {
    pub fn ctx(&self) -> BlockCtx {
        BlockCtx {
            chain_id: self.chain_id.clone(),
            height: self.height,
            time_unix_nanos: self.time_nanos,
            last_commit_hash: hex::decode(&self.last_commit_hash).unwrap(),
            ..Default::default()
        }
    }
}

#[derive(Deserialize)]
pub(crate) struct Tx {
    pub name: String,
    from: String,
    to: Option<String>,
    pub nonce: u64,
    value: String,
    gas_limit: u64,
    pub gas_price: u64,
    data: String,
    access_list: Vec<Access>,
    pub gas_used: u64,
    pub vm_error: String,
    ret: String,
    logs: Vec<Log>,
    pub events: Vec<Event>,
    pub diff: Records,
    /// Run for its effect on later transactions, but not compared.
    #[serde(default)]
    uncompared: bool,
    /// What changed since the transaction before this one.
    #[serde(default)]
    pub before: Records,
    /// Contract queries, for precompiles that send one.
    #[serde(default)]
    wasm_queries: Vec<WasmQuery>,
}

/// A query as Go ran it on its own, outside the EVM.
#[derive(Clone, Deserialize)]
struct WasmQuery {
    contract: String,
    msg: String,
    gas: u64,
    answer: String,
    error: String,
}

/// Stands in for the Wasm module: gives Go's answers to the same queries.
#[derive(Default)]
pub(crate) struct Recorded(RefCell<VecDeque<WasmQuery>>);

impl WasmContracts for Recorded {
    fn query(
        &self,
        state: WasmState<'_>,
        contract: &[u8],
        msg: &[u8],
    ) -> Result<Vec<u8>, WasmError> {
        let q = self.0.borrow_mut().pop_front().expect("Go sent no query");
        assert_eq!(hex::encode_prefixed(contract), q.contract);
        assert_eq!(hex::encode_prefixed(msg), q.msg);
        state.gas.consume(q.gas).map_err(|_| WasmError::OutOfGas)?;
        if !q.error.is_empty() {
            return Err(WasmError::Failed(q.error));
        }
        Ok(hex::decode(&q.answer).unwrap())
    }
    fn check_json(&self, _: &[u8]) -> Result<(), String> {
        unreachable!("only queries are recorded")
    }
    fn check_instantiate(&self, _: &Instantiate<'_>) -> Result<(), String> {
        unreachable!("only queries are recorded")
    }
    fn execute(
        &self,
        _: WasmState<'_>,
        _: &[u8],
        _: &[u8],
        _: &[u8],
        _: &[Coin],
    ) -> Result<Vec<u8>, WasmError> {
        unreachable!("only queries are recorded")
    }
    fn instantiate(
        &self,
        _: WasmState<'_>,
        _: &Instantiate<'_>,
    ) -> Result<(Vec<u8>, Vec<u8>), WasmError> {
        unreachable!("only queries are recorded")
    }
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Access {
    address: String,
    storage_keys: Vec<String>,
}

#[derive(Debug, Deserialize, PartialEq)]
struct Log {
    address: String,
    topics: Vec<String>,
    data: String,
}

#[derive(Debug, Deserialize, PartialEq)]
pub(crate) struct Event {
    pub kind: String,
    pub attributes: Vec<(String, String)>,
}

pub(crate) fn addr(s: &str) -> Address {
    s.parse().unwrap()
}

pub(crate) fn batch(records: &Records) -> Batch {
    records
        .iter()
        .map(|(k, v)| {
            (
                hex::decode(k).unwrap(),
                v.as_ref().map(|v| hex::decode(v).unwrap()),
            )
        })
        .collect()
}

pub(crate) fn config<'a>(
    b: &Block,
    precompiles: &'a [&'a dyn Precompile],
    limit_abi: bool,
) -> BlockConfig<'a> {
    BlockConfig {
        ctx: b.ctx(),
        evm_chain_id: b.evm_chain_id,
        coinbase: addr(&b.coinbase),
        gas_limit: b.gas_limit,
        base_fee_wei: b.base_fee,
        block_hash: &|n| keccak256(n.to_be_bytes()),
        bank: &NativeBank,
        precompiles,
        limit_logs: true,
        limit_abi,
    }
}

impl Tx {
    pub fn message(&self) -> Message {
        let slot = |s: &String| s.parse::<B256>().unwrap().into();
        Message {
            from: addr(&self.from),
            to: self.to.as_deref().map(addr),
            nonce: self.nonce,
            value: U256::from_str_radix(&self.value, 10).unwrap(),
            gas_limit: self.gas_limit,
            gas_price: self.gas_price.into(),
            data: Bytes::from(hex::decode(&self.data).unwrap()),
            access_list: self
                .access_list
                .iter()
                .map(|a| {
                    (addr(&a.address), a.storage_keys.iter().map(slot).collect())
                })
                .collect(),
        }
    }
}

/// Records as text, so that a mismatch can be read.
pub(crate) fn show(batch: &Batch) -> Vec<String> {
    batch
        .iter()
        .map(|(k, v)| {
            let key = k.escape_ascii();
            match v {
                Some(v) => format!("{key} = {}", v.escape_ascii()),
                None => format!("{key} deleted"),
            }
        })
        .collect()
}

/// Go writes one U+FFFD into JSON for each byte that is not UTF-8.
pub(crate) fn go_json(text: &str) -> String {
    let mut out = String::new();
    for chunk in crate::text_bytes(text).utf8_chunks() {
        out.push_str(chunk.valid());
        out.extend(chunk.invalid().iter().map(|_| '\u{fffd}'));
    }
    out
}

fn replay(text: &str) -> Vec<String> {
    let file: File = serde_json::from_str(text).unwrap();
    let contracts = Recorded::default();
    let oracle = OraclePrecompile {
        contracts: &contracts,
    };
    let precompiles: [&dyn Precompile; 2] = [&FunToken, &oracle];
    replay_file(&file, &precompiles, &contracts)
}

/// Returns a description of each transaction that differs.
pub(crate) fn replay_file(
    file: &File,
    precompiles: &[&dyn Precompile],
    contracts: &Recorded,
) -> Vec<String> {
    let mut state = MemStore::default();
    apply(batch(&file.state), &mut state).unwrap();
    let block = config(&file.block, precompiles, file.limit_abi);
    let mut failures = vec![];
    let mut last_error = None;
    for tx in &file.txs {
        apply(batch(&tx.before), &mut state).unwrap();
        let msg = tx.message();
        contracts.0.borrow_mut().extend(tx.wasm_queries.clone());
        let out = transact(&state, &block, &msg, &mut last_error).unwrap();
        let unsent = std::mem::take(&mut *contracts.0.borrow_mut()).len();
        let mut wrong = vec![];
        let mut check = |what: &str, got: String, want: String| {
            if got != want {
                wrong.push(format!("  {what}\n    rust {got}\n    go   {want}"));
            }
        };
        check(
            "gas",
            out.receipt.gas_used.to_string(),
            tx.gas_used.to_string(),
        );
        check("unsent queries", unsent.to_string(), "0".into());
        check("error", go_json(&out.receipt.vm_error), tx.vm_error.clone());
        check(
            "output",
            hex::encode_prefixed(&out.receipt.output),
            tx.ret.clone(),
        );
        let logs: Vec<Log> = out
            .logs
            .iter()
            .map(|l| Log {
                address: hex::encode_prefixed(l.address),
                topics: l
                    .data
                    .topics()
                    .iter()
                    .map(hex::encode_prefixed)
                    .collect(),
                data: hex::encode_prefixed(&l.data.data),
            })
            .collect();
        check("logs", format!("{logs:?}"), format!("{:?}", tx.logs));
        let events: Vec<Event> = out
            .events
            .into_iter()
            .map(|e| Event {
                kind: e.kind,
                attributes: e.attributes,
            })
            .collect();
        check("events", format!("{events:?}"), format!("{:?}", tx.events));
        let mut writes = out.writes;
        // The wei delta lives in a transient store, which Go does not commit.
        writes.retain(|k, v| {
            !k.starts_with(b"transient_") && state.get(k).unwrap() != *v
        });
        let want = batch(&tx.diff);
        let (got_state, want_state) = (show(&writes), show(&want));
        for line in &got_state {
            if !want_state.contains(line) {
                check("state", line.clone(), "no such write".into());
            }
        }
        for line in &want_state {
            if !got_state.contains(line) {
                check("state", "no such write".into(), line.clone());
            }
        }
        if !wrong.is_empty() && !tx.uncompared {
            failures.push(format!("{}:\n{}", tx.name, wrong.join("\n")));
        }
        // Follow Go's state, so that one difference is not reported twice.
        apply(want, &mut state).unwrap();
    }
    failures
}

pub(crate) fn vectors(file: &str) -> String {
    let path = format!("{}/testdata/{file}", env!("CARGO_MANIFEST_DIR"));
    std::fs::read_to_string(&path).unwrap_or_else(|e| panic!("{path}: {e}"))
}

fn assert_replays(text: &str) {
    assert_equal(replay(text));
}

fn assert_equal(failures: Vec<String>) {
    let first: Vec<_> = failures.iter().take(20).map(String::as_str).collect();
    let names: Vec<_> = failures
        .iter()
        .filter_map(|f| f.split(':').next())
        .collect();
    assert!(
        failures.is_empty(),
        "{} differ: {}\n{}",
        failures.len(),
        names.join(", "),
        first.join("\n")
    );
}

#[test]
fn prevrandao_matches_go() {
    let blocks: Vec<Block> =
        serde_json::from_str(&vectors("prevrandao.json")).unwrap();
    for b in blocks {
        let got = crate::exec::prevrandao(&b.ctx()).to_string();
        assert_eq!(got, b.prevrandao, "{} {}", b.time_nanos, b.last_commit_hash);
    }
}

#[test]
fn scenarios_match_go() {
    assert_replays(&vectors("scenarios.json"));
}

#[test]
fn every_opcode_matches_go() {
    assert_replays(&vectors("opcodes.json"));
}

#[test]
fn random_programs_match_go() {
    assert_replays(&vectors("random.json"));
}

#[test]
fn funtoken_calls_match_go() {
    assert_replays(&vectors("funtoken.json"));
}

#[test]
fn random_funtoken_calls_match_go() {
    assert_replays(&vectors("random_funtoken.json"));
}

#[test]
fn oracle_calls_match_go() {
    assert_replays(&vectors("oracle.json"));
}

#[test]
fn wasm_calls_match_go() {
    assert_equal(crate::wasm_host_test::replay(&vectors("wasm.json")));
}

#[test]
fn read_only_frames_match_go() {
    assert_replays(&vectors("read_only.json"));
}

#[test]
fn limits_match_go() {
    assert_replays(&vectors("limits.json"));
}

/// Replays large files written with `VECTOR_DIR`, side by side.
#[test]
#[ignore = "needs VECTOR_FILES, separated by colons"]
fn vector_files_match_go() {
    let files = std::env::var("VECTOR_FILES").unwrap();
    std::thread::scope(|s| {
        for path in files.split(':') {
            s.spawn(move || {
                let text = std::fs::read_to_string(path).unwrap();
                if path.contains("ethereum_tx") {
                    crate::ethereum_tx_test::assert_replays(&text);
                } else if path.contains("wasm") {
                    assert_equal(crate::wasm_host_test::replay(&text));
                } else {
                    assert_replays(&text);
                }
            });
        }
    });
}
