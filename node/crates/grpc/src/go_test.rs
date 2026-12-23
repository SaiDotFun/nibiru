//! Compares both servers with a Go node, over the network and byte for byte.
//!
//! `record` runs against a live node and writes `testdata/node.jsonl`: every
//! request, Go's answer, and what the backend returned. `replay` needs only that
//! file.
//!
//! The recorded node is `ud/rome-base` at ad608f30a, built with `-trimpath`. To
//! record again, from `node/`:
//!
//! ```text
//! WASM=../evm/precompile/test/hello_world_counter.wasm
//! python3 crates/grpc/testdata/localnet.py NIBID HOME $WASM
//! GO_NODE_HOME=HOME cargo test -p nibiru-node-grpc record -- --ignored
//! kill $(cat HOME/pid)
//! ```

use std::collections::BTreeMap;
use std::io::{Read, Write};
use std::net::TcpStream;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use base64::prelude::{Engine, BASE64_STANDARD, BASE64_URL_SAFE};
use bytes::Bytes;
use nibiru_bft_types::proto::{abci, p2p, types as pb};
use nibiru_bft_state::CommittedBlock;
use nibiru_bft_types::{
    Block, BlockId, BlockMeta, ConsensusParams, Evidence, Hash, PublicKey, Validator,
};
use nibiru_node_rpc::transport::Limits;
use nibiru_node_rpc::{
    ChainBackend, Error, FoundCommit, GoNode, Heights, Mempool, NodeStatus,
};
use prost::Message;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;
use serde_json::{json, Value};
use tokio::sync::broadcast;
use tonic::transport::Endpoint;
use tonic::{Code, Request};

use crate::grpc::Raw;
use crate::from_json::from_json;
use crate::json::to_json;
use crate::methods::{METHODS, POOL};
use crate::service::{GetTxResponse, NodeInfoResponse};
use crate::{serve_grpc, serve_rest, Service, VersionInfo, HEIGHT_HEADER};

const FILE: &str = concat!(env!("CARGO_MANIFEST_DIR"), "/testdata/node.jsonl");

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct Case {
    /// `GET` if absent, or `POST` if there is a body.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub verb: Option<String>,
    /// A REST path, or a gRPC path when `request` is set.
    pub path: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub request: Option<String>,
    /// The body of a REST `POST`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub post: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub height: Option<String>,
}

/// An HTTP status or a gRPC code, the height header, and the body. For a gRPC
/// error the body is its message.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Answer {
    pub code: i32,
    height: Option<String>,
    pub body: String,
}

#[derive(Serialize, Deserialize)]
#[serde(untagged)]
enum Line {
    Case { case: Case, go: Answer },
    Backend { backend: String, value: Option<String> },
}

/// Records what a Go node answers the service, or repeats it.
pub struct Tape {
    node: Option<GoNode>,
    pub seen: Mutex<BTreeMap<String, Option<String>>>,
}

impl Tape {
    fn get(
        &self,
        key: String,
        ask: impl FnOnce(&GoNode) -> Result<Option<Vec<u8>>, Error>,
    ) -> Result<Option<Vec<u8>>, Error> {
        let mut seen = self.seen.lock().unwrap();
        if let Some(node) = &self.node {
            let value = match ask(node) {
                Ok(value) => value.map(|v| BASE64_STANDARD.encode(v)),
                Err(e) => Some(format!("!{e}")),
            };
            seen.insert(key.clone(), value);
        }
        match seen.get(&key).unwrap_or_else(|| panic!("not recorded: {key}")) {
            None => Ok(None),
            Some(v) => match v.strip_prefix('!') {
                Some(e) => Err(Error(e.into())),
                None => Ok(Some(BASE64_STANDARD.decode(v).unwrap())),
            },
        }
    }
}

impl ChainBackend for Tape {
    fn heights(&self) -> Result<Heights, Error> {
        let value = self.get("heights".into(), |n| {
            let h = n.heights()?;
            Ok(Some(format!("{} {}", h.base, h.latest).into_bytes()))
        })?;
        let text = String::from_utf8(value.unwrap()).unwrap();
        let (base, latest) = text.split_once(' ').unwrap();
        Ok(Heights { base: base.parse().unwrap(), latest: latest.parse().unwrap() })
    }
    fn meta(&self, height: i64) -> Result<Option<BlockMeta>, Error> {
        let value = self.get(format!("meta {height}"), |n| {
            let meta = n.meta(height)?;
            Ok(meta.map(|m| pb::BlockMeta::from(&m).encode_to_vec()))
        })?;
        Ok(value.map(|v| pb::BlockMeta::decode(&v[..]).unwrap().try_into().unwrap()))
    }
    fn block(&self, height: i64) -> Result<Option<(BlockId, Block)>, Error> {
        let id = self.get(format!("block id {height}"), |n| {
            let found = n.block(height)?;
            Ok(found.map(|(id, _)| pb::BlockId::from(&id).encode_to_vec()))
        })?;
        let block = self.get(format!("block {height}"), |n| {
            Ok(n.block(height)?.map(|(_, block)| block.encode().to_vec()))
        })?;
        Ok(id.zip(block).map(|(id, block)| {
            let id = pb::BlockId::decode(&id[..]).unwrap();
            (Some(id).try_into().unwrap(), Block::decode(block.into()).unwrap())
        }))
    }
    fn status(&self) -> Result<NodeStatus, Error> {
        let info = self.get("node info".into(), |n| {
            Ok(Some(n.status()?.node_info.encode_to_vec()))
        })?;
        Ok(NodeStatus {
            node_info: p2p::DefaultNodeInfo::decode(&info.unwrap()[..]).unwrap(),
            public_key: PublicKey([0; 32]),
            catching_up: false,
        })
    }
    fn query(&self, request: abci::RequestQuery) -> Result<abci::ResponseQuery, Error> {
        let data = BASE64_STANDARD.encode(&request.data);
        let key = format!("query {} {} {data}", request.path, request.height);
        let value = self.get(key, |n| Ok(Some(n.query(request)?.encode_to_vec())))?;
        Ok(abci::ResponseQuery::decode(&value.unwrap()[..]).unwrap())
    }
    fn broadcast_tx(&self, tx: Bytes) -> Result<abci::ResponseCheckTx, Error> {
        let key = format!("broadcast {}", BASE64_STANDARD.encode(&tx));
        let value = self.get(key, |n| Ok(Some(n.broadcast_tx(tx)?.encode_to_vec())))?;
        Ok(abci::ResponseCheckTx::decode(&value.unwrap()[..]).unwrap())
    }
    fn broadcast_tx_async(&self, tx: Bytes) -> Result<(), Error> {
        let key = format!("async {}", BASE64_STANDARD.encode(&tx));
        self.get(key, |n| n.broadcast_tx_async(tx).map(|()| None)).map(|_| ())
    }
    fn tx(&self, hash: &[u8]) -> Result<Option<abci::TxResult>, Error> {
        let value = self.get(format!("tx {}", hex::encode(hash)), |n| {
            Ok(n.tx(hash)?.map(|tx| tx.encode_to_vec()))
        })?;
        Ok(value.map(|v| abci::TxResult::decode(&v[..]).unwrap()))
    }

    // The service calls none of these.
    fn height_of(&self, _: &[u8]) -> Result<Option<i64>, Error> {
        unreachable!()
    }
    fn results(&self, _: i64) -> Result<Option<Arc<abci::ResponseFinalizeBlock>>, Error> {
        unreachable!()
    }
    fn commit(&self, _: i64) -> Result<Option<FoundCommit>, Error> {
        unreachable!()
    }
    fn subscribe(&self) -> broadcast::Receiver<Arc<CommittedBlock>> {
        unreachable!()
    }
    fn validators(&self, _: i64) -> Result<Option<Vec<Validator>>, Error> {
        unreachable!()
    }
    fn consensus_params(&self, _: i64) -> Result<Option<ConsensusParams>, Error> {
        unreachable!()
    }
    fn genesis(&self) -> Result<Arc<RawValue>, Error> {
        unreachable!()
    }
    fn peer_count(&self) -> Result<usize, Error> {
        unreachable!()
    }
    fn net_info(&self) -> Result<Box<RawValue>, Error> {
        unreachable!()
    }
    fn consensus_state(&self) -> Result<Box<RawValue>, Error> {
        unreachable!()
    }
    fn dump_consensus_state(&self) -> Result<Box<RawValue>, Error> {
        unreachable!()
    }
    fn app_info(&self) -> Result<abci::ResponseInfo, Error> {
        unreachable!()
    }
    fn check_tx(&self, _: Bytes) -> Result<abci::ResponseCheckTx, Error> {
        unreachable!()
    }
    fn mempool(&self, _: usize) -> Result<Mempool, Error> {
        unreachable!()
    }
    fn height_of_eth_tx(&self, _: &[u8; 32]) -> Result<Option<i64>, Error> {
        unreachable!()
    }
    fn broadcast_evidence(&self, _: Evidence) -> Result<Hash, Error> {
        unreachable!()
    }
}

/// Requests for every served method, with the names of one test chain.
fn cases(net: &Value) -> Vec<Case> {
    let name = |key: &str| net[key].as_str().unwrap().to_owned();
    let (alice, validator) = (name("alice"), name("validator"));
    let (contract, valoper) = (name("contract"), name("valoper"));
    let nobody = "nibi1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"; // wrong checksum
    let empty = nibiru_node_tx::to_bech32(&[7; 20]);
    let smart = |query: &str| BASE64_STANDARD.encode(query);

    let mut all = Vec::new();
    let mut rest = |path: String| {
        all.push(Case { path, ..Default::default() });
    };
    for address in [&alice, &validator, &contract, &empty, nobody, "x"] {
        rest(format!("/cosmos/auth/v1beta1/accounts/{address}"));
        rest(format!("/cosmos/bank/v1beta1/balances/{address}"));
        rest(format!("/cosmwasm/wasm/v1/contract/{address}"));
        rest(format!("/cosmwasm/wasm/v1/contract/{address}/state"));
    }
    for query in [
        "?pagination.limit=1",
        "?pagination.limit=2&pagination.count_total=true",
        "?pagination.limit=1&pagination.key=dXVzZGM=",
        "?pagination.limit=1&pagination.key=dXVzZGM%3D",
        "?pagination.offset=1&pagination.reverse=true",
        "?pagination.limit=x",
        "?pagination.limit=-1",
        "?pagination.reverse=maybe",
        "?pagination.key=!",
        "?unknown=1&pagination.unknown=2&address=nibi1",
        "?pagination=1",
        "?pagination.limit.more=1",
    ] {
        rest(format!("/cosmos/bank/v1beta1/balances/{alice}{query}"));
    }
    for query in [
        r#"{"count":{}}"#,
        r#"{ "count" : {} }"#,
        r#"{"missing":{}}"#,
        "not json",
    ] {
        let path = format!("/cosmwasm/wasm/v1/contract/{contract}/smart/");
        rest(format!("{path}{}", smart(query)));
        rest(format!("{path}{}", BASE64_URL_SAFE.encode(query)));
    }
    rest(format!("/cosmwasm/wasm/v1/contract/{contract}/smart/???"));
    rest(format!("/cosmwasm/wasm/v1/contract/{contract}/smart/%zz"));
    rest(format!("/cosmwasm/wasm/v1/contract/{contract}/smart/!!!"));
    rest(format!("/cosmwasm/wasm/v1/contract/{contract}/raw/Y29uZmln"));
    rest(format!("/cosmwasm/wasm/v1/contract/{contract}/raw/bWlzc2luZw=="));
    rest("/cosmwasm/wasm/v1/code".into());
    rest("/cosmos/bank/v1beta1/denoms_metadata".into());
    rest(format!("/cosmos/bank/v1beta1/balances/{alice}/by_denom?denom=unibi"));
    rest(format!("/cosmos/bank/v1beta1/balances/{alice}/by_denom?denom=none"));
    rest(format!("/cosmos/bank/v1beta1/balances/{alice}/by_denom"));
    rest(format!("/cosmos/bank/v1beta1/balances/{alice}/by_denom?denom=%3C%26%3E%C3%A9"));
    rest(format!("/cosmwasm/wasm/v1/contract/{contract}/raw/Y29uZ"));
    for hash in net["txs"].as_object().unwrap().values() {
        rest(format!("/cosmos/tx/v1beta1/txs/{}", hash.as_str().unwrap()));
    }
    let sent = net["txs"]["send"].as_str().unwrap();
    rest(format!("/cosmos/tx/v1beta1/txs/{}", sent.to_lowercase()));
    for hash in ["00".repeat(32), "0x00".into(), "abc".into(), "ab".into()] {
        rest(format!("/cosmos/tx/v1beta1/txs/{hash}"));
    }
    for path in [
        "node_info", "syncing", "blocks/latest", "blocks/1", "blocks/2", "blocks/3",
        "blocks/9999999", "blocks/0", "blocks/-1", "blocks/x", "blocks",
    ] {
        rest(format!("/cosmos/base/tendermint/v1beta1/{path}"));
    }
    for path in [
        "validators".into(),
        "validators?status=BOND_STATUS_BONDED".into(),
        "validators?status=BOND_STATUS_UNBONDED".into(),
        "validators?status=nonsense".into(),
        "pool".into(),
        format!("validators/{valoper}/delegations"),
        format!("validators/{valoper}/unbonding_delegations"),
        format!("delegations/{alice}"),
        format!("delegations/{empty}"),
        format!("delegators/{alice}/unbonding_delegations"),
        format!("delegators/{empty}/unbonding_delegations"),
        format!("delegators/{alice}/redelegations"),
    ] {
        rest(format!("/cosmos/staking/v1beta1/{path}"));
    }
    for path in [
        "/cosmos/gov/v1/proposals",
        "/cosmos/gov/v1/proposals?proposal_status=1",
        "/cosmos/gov/v1/proposals?proposal_status=PROPOSAL_STATUS_PASSED",
        "/cosmos/gov/v1/proposals?proposal_status=77",
        "/nibiru/inflation/v1/period",
        "/nibiru/inflation/v1/params",
        "/nibiru/evm/v1/funtoken/unibi",
        "/nibiru/evm/v1/funtoken/uusdc",
        "/",
        "/cosmos/nothing",
    ] {
        rest(path.into());
    }

    let post = |path: &str, body: Value| Case {
        path: path.into(),
        post: Some(match body {
            Value::String(text) => text,
            json => json.to_string(),
        }),
        ..Default::default()
    };
    let signed = |name: &str| net["signed"][name].clone();
    let simulate = "/cosmos/tx/v1beta1/simulate";
    for name in ["good", "poor", "stale"] {
        all.push(post(simulate, json!({ "tx_bytes": signed(name) })));
        all.push(post(simulate, json!({ "txBytes": signed(name) })));
    }
    all.push(post(simulate, json!({})));
    all.push(post(simulate, json!("")));

    for (verb, path) in [
        ("POST", "/cosmos/bank/v1beta1/denoms_metadata"),
        ("PUT", "/cosmos/bank/v1beta1/denoms_metadata"),
        ("GET", simulate),
    ] {
        let verb = Some(verb.into());
        all.push(Case { verb, path: path.into(), ..Default::default() });
    }

    let mut grpc = |method: &str, body: Value| {
        let path = format!("/{method}");
        let found = METHODS.iter().find(|m| m.path == path).unwrap();
        let bytes = from_json(&found.descriptor.input(), &body.to_string()).unwrap();
        all.push(Case {
            path,
            request: Some(BASE64_STANDARD.encode(bytes)),
            ..Default::default()
        });
    };
    for address in [&alice, &contract, &empty, nobody, ""] {
        grpc("cosmos.auth.v1beta1.Query/Account", json!({ "address": address }));
        grpc("cosmos.bank.v1beta1.Query/AllBalances", json!({ "address": address }));
        let one = json!({ "address": address, "denom": "uusdc" });
        grpc("cosmos.bank.v1beta1.Query/Balance", one);
        for method in ["ContractInfo", "AllContractState"] {
            grpc(&format!("cosmwasm.wasm.v1.Query/{method}"), json!({ "address": address }));
        }
        let count = json!({ "address": address, "query_data": smart(r#"{"count":{}}"#) });
        grpc("cosmwasm.wasm.v1.Query/SmartContractState", count);
    }
    grpc("cosmos.bank.v1beta1.Query/DenomsMetadata", json!({}));
    for query in [r#"{"missing":{}}"#, "not json", ""] {
        let body = json!({ "address": contract, "query_data": smart(query) });
        grpc("cosmwasm.wasm.v1.Query/SmartContractState", body);
    }
    for key in ["config", "missing"] {
        let body = json!({ "address": contract, "query_data": smart(key) });
        grpc("cosmwasm.wasm.v1.Query/RawContractState", body);
    }
    grpc("cosmwasm.wasm.v1.Query/Codes", json!({}));
    let txs = net["txs"].as_object().unwrap().values().cloned();
    for hash in txs.chain([json!("00".repeat(32)), json!(""), json!("zz")]) {
        grpc("cosmos.tx.v1beta1.Service/GetTx", json!({ "hash": hash }));
    }
    for name in ["good", "poor", "stale"] {
        let body = json!({ "tx_bytes": signed(name) });
        grpc("cosmos.tx.v1beta1.Service/Simulate", body);
    }
    grpc("cosmos.tx.v1beta1.Service/Simulate", json!({}));
    for method in ["GetNodeInfo", "GetSyncing", "GetLatestBlock"] {
        grpc(&format!("cosmos.base.tendermint.v1beta1.Service/{method}"), json!({}));
    }
    for height in ["1", "3", "9999999", "0", "-1"] {
        let body = json!({ "height": height });
        grpc("cosmos.base.tendermint.v1beta1.Service/GetBlockByHeight", body);
    }
    let staking = [
        ("Validators", json!({})),
        ("Pool", json!({})),
        ("ValidatorDelegations", json!({ "validator_addr": valoper })),
        ("ValidatorUnbondingDelegations", json!({ "validator_addr": valoper })),
        ("ValidatorDelegations", json!({})),
        ("DelegatorDelegations", json!({ "delegator_addr": alice })),
        ("DelegatorUnbondingDelegations", json!({ "delegator_addr": alice })),
        ("Redelegations", json!({ "delegator_addr": alice })),
        ("Redelegations", json!({ "src_validator_addr": valoper })),
    ];
    for (method, body) in staking {
        grpc(&format!("cosmos.staking.v1beta1.Query/{method}"), body);
    }
    grpc("cosmos.gov.v1.Query/Proposals", json!({}));
    grpc("nibiru.inflation.v1.Query/Period", json!({}));
    grpc("nibiru.inflation.v1.Query/Params", json!({}));
    for token in ["uusdc", "unibi", ""] {
        grpc("eth.evm.v1.Query/FunTokenMapping", json!({ "token": token }));
    }
    grpc("nibiru.sudo.v1.Query/QueryZeroGasActors", json!({}));

    // Heights, on an application query and on one of this crate's own.
    let picked: Vec<Case> = all
        .iter()
        .filter(|c| {
            c.path.ends_with(&format!("/balances/{alice}"))
                || c.path.ends_with("/syncing")
                || c.path.ends_with("Query/AllBalances")
                || c.path.ends_with("Service/GetSyncing")
        })
        .cloned()
        .collect();
    for case in picked {
        for height in ["0", "2", "9999999", "-1", "x", ""] {
            all.push(Case { height: Some(height.into()), ..case.clone() });
        }
    }

    // Last, because the mempool remembers. Each is refused, or sent before.
    let refused = [
        json!({ "tx_bytes": "AAAA", "mode": "BROADCAST_MODE_SYNC" }),
        json!({ "tx_bytes": "AAAB", "mode": 2 }),
        json!({ "tx_bytes": signed("stale"), "mode": "BROADCAST_MODE_SYNC" }),
        json!({ "tx_bytes": "AAAA" }),
        json!({ "tx_bytes": "AAAA", "mode": "BROADCAST_MODE_BLOCK" }),
        json!({ "mode": "BROADCAST_MODE_SYNC" }),
        json!({ "tx_bytes": "AAAC", "mode": "BROADCAST_MODE_ASYNC" }),
    ];
    for body in refused {
        all.push(post("/cosmos/tx/v1beta1/txs", body.clone()));
        let input = METHODS.iter().find(|m| m.path.ends_with("BroadcastTx")).unwrap();
        let bytes = from_json(&input.descriptor.input(), &body.to_string()).unwrap();
        all.push(Case {
            path: input.path.clone(),
            request: Some(BASE64_STANDARD.encode(bytes)),
            ..Default::default()
        });
    }
    all
}

pub struct Servers {
    pub rest: String,
    pub grpc: String,
}

pub async fn ask(servers: &Servers, case: &Case) -> Answer {
    match &case.request {
        Some(request) => ask_grpc(&servers.grpc, case, request).await,
        None => {
            let (address, case) = (servers.rest.clone(), case.clone());
            tokio::task::spawn_blocking(move || ask_rest(&address, &case))
                .await
                .unwrap()
        }
    }
}

async fn ask_grpc(address: &str, case: &Case, request: &str) -> Answer {
    let channel = Endpoint::new(format!("http://{address}")).unwrap();
    let mut client = tonic::client::Grpc::new(channel.connect().await.unwrap());
    client.ready().await.unwrap();
    let mut request = Request::new(Bytes::from(BASE64_STANDARD.decode(request).unwrap()));
    if let Some(height) = &case.height {
        let metadata = request.metadata_mut();
        metadata.insert(HEIGHT_HEADER, height.parse().unwrap());
    }
    let path = case.path.parse().unwrap();
    match client.unary(request, path, Raw).await {
        Ok(response) => Answer {
            code: 0,
            height: response
                .metadata()
                .get(HEIGHT_HEADER)
                .map(|v| v.to_str().unwrap().into()),
            body: BASE64_STANDARD.encode(response.get_ref()),
        },
        Err(status) => Answer {
            code: status.code() as i32,
            height: None,
            body: status.message().into(),
        },
    }
}

/// HTTP/1.0, so that no response is chunked.
fn ask_rest(address: &str, case: &Case) -> Answer {
    let verb = match (&case.verb, &case.post) {
        (Some(verb), _) => verb,
        (None, Some(_)) => "POST",
        (None, None) => "GET",
    };
    let body = case.post.as_deref().unwrap_or_default();
    let height = match &case.height {
        Some(height) => format!("{HEIGHT_HEADER}: {height}\r\n"),
        None => String::new(),
    };
    let request = format!(
        "{verb} {} HTTP/1.0\r\nHost: test\r\nContent-Length: {}\r\n{height}\r\n{body}",
        case.path,
        body.len(),
    );
    let mut stream = TcpStream::connect(address).unwrap();
    // In one piece, because Go may answer and close before reading the rest.
    stream.write_all(request.as_bytes()).unwrap();
    let mut text = String::new();
    stream.read_to_string(&mut text).unwrap();
    let (head, body) = text.split_once("\r\n\r\n").unwrap();
    let code = head.split(' ').nth(1).unwrap().parse().unwrap();
    let height = head.lines().find_map(|line| {
        let (name, value) = line.split_once(": ")?;
        name.eq_ignore_ascii_case(&format!("grpc-metadata-{HEIGHT_HEADER}"))
            .then(|| value.to_owned())
    });
    // An error's height differs with where Go found the error.
    let height = height.filter(|_| code == 200);
    Answer { code, height, body: body.into() }
}

async fn serve(tape: Arc<Tape>, version: VersionInfo) -> Servers {
    let timeout = Duration::from_secs(20);
    start(tape, version, 16, timeout, Limits::default(), 900).await
}

pub async fn start(
    tape: Arc<Tape>,
    version: VersionInfo,
    max_running: usize,
    timeout: Duration,
    limits: Limits,
    grpc_connections: usize,
) -> Servers {
    let service = Service::new(tape, version, max_running, timeout);
    let bind = || tokio::net::TcpListener::bind("127.0.0.1:0");
    let (rest, grpc) = (bind().await.unwrap(), bind().await.unwrap());
    let servers = Servers {
        rest: rest.local_addr().unwrap().to_string(),
        grpc: grpc.local_addr().unwrap().to_string(),
    };
    let forever = std::future::pending;
    tokio::spawn(serve_rest(service.clone(), rest, limits, false, forever()));
    tokio::spawn(serve_grpc(service, grpc, grpc_connections, forever()));
    servers
}

/// The two differences that are allowed, both in errors.
///
/// Some builds of Go put spaces into the JSON, so that nobody relies on its form.
///
/// Go writes `codespace wasm code 22: TEXT: DETAIL` for a module's own error.
/// The application's ABCI query has only `DETAIL: TEXT`.
fn expected(go: &Answer) -> Answer {
    let mut go = go.clone();
    if go.body.starts_with("{\"code\":") {
        go.body = go.body.replacen(", \"message\":", ",\"message\":", 1);
        if let Some(message) = go.body.strip_suffix(", \"details\":[]}") {
            go.body = format!("{message},\"details\":[]}}");
        }
    }
    let end = go.body.find("\",\"details\":[]}").unwrap_or(go.body.len());
    let Some(start) = go.body.find("codespace ") else { return go };
    let error = &go.body[start..end];
    if error.starts_with("codespace sdk ") || !error.contains(" code ") {
        return go;
    }
    let mut parts = error.splitn(3, ": ").skip(1);
    let (text, detail) = (parts.next().unwrap(), parts.next().unwrap());
    let ours = format!("{detail}: {text}");
    go.body.replace_range(start..end, &ours);
    go
}

/// Returns a description of each difference.
async fn compare(servers: &Servers, all: &[(Case, Answer)]) -> Vec<String> {
    let mut wrong = Vec::new();
    for (case, go) in all {
        let ours = ask(servers, case).await;
        let go = &expected(go);
        if ours != *go {
            wrong.push(format!("{case:?}\n  go   {go:?}\n  ours {ours:?}"));
        }
    }
    wrong
}

/// The version that the Go node gave, for ours to give too.
fn go_version(all: &[(Case, Answer)]) -> VersionInfo {
    let is_node_info = |c: &Case| c.path.ends_with("Service/GetNodeInfo");
    let (_, go) = all.iter().find(|(case, _)| is_node_info(case)).unwrap();
    let info = BASE64_STANDARD.decode(&go.body).unwrap();
    let info = NodeInfoResponse::decode(&info[..]).unwrap();
    info.application_version.unwrap()
}

pub fn recorded() -> (Vec<(Case, Answer)>, Arc<Tape>, VersionInfo) {
    let (mut all, mut seen) = (Vec::new(), BTreeMap::new());
    for line in std::fs::read_to_string(FILE).unwrap().lines() {
        match serde_json::from_str(line).unwrap() {
            Line::Case { case, go } => all.push((case, go)),
            Line::Backend { backend, value } => {
                seen.insert(backend, value);
            }
        }
    }
    let version = go_version(&all);
    let tape = Arc::new(Tape { node: None, seen: Mutex::new(seen) });
    (all, tape, version)
}

fn fail(wrong: Vec<String>, total: usize) {
    let shown = wrong.iter().map(|w| w.chars().take(1500).collect::<String>());
    let shown: Vec<_> = shown.collect();
    assert!(wrong.is_empty(), "{} of {total} differ\n{}", wrong.len(), shown.join("\n"));
}

#[tokio::test(flavor = "multi_thread")]
#[ignore = "needs a Go node, see the top of the file"]
async fn record() {
    let home = std::env::var("GO_NODE_HOME").expect("GO_NODE_HOME is the home of localnet.py");
    let net = std::fs::read_to_string(format!("{home}/txs.json")).unwrap();
    let go = Servers { rest: "127.0.0.1:47317".into(), grpc: "127.0.0.1:47090".into() };
    let mut all = Vec::new();
    for case in cases(&serde_json::from_str(&net).unwrap()) {
        let answer = ask(&go, &case).await;
        all.push((case, answer));
    }
    let node = tokio::task::spawn_blocking(|| GoNode::connect("http://127.0.0.1:47657"));
    let node = node.await.unwrap().unwrap();
    let height = all.iter().find_map(|(_, answer)| answer.height.clone()).unwrap();
    let tape = Arc::new(Tape { node: Some(node), seen: Default::default() });
    let servers = serve(tape.clone(), go_version(&all)).await;
    let wrong = compare(&servers, &all).await;

    let now = tape.node.as_ref().unwrap().heights().unwrap().latest;
    assert_eq!(height, now.to_string(), "a new block came, start localnet.py again");

    let mut file = String::new();
    let total = all.len();
    let answers = all.into_iter().map(|(case, go)| Line::Case { case, go });
    let seen = tape.seen.lock().unwrap().clone();
    let backend = seen
        .into_iter()
        .map(|(backend, value)| Line::Backend { backend, value });
    for line in answers.chain(backend) {
        file += &serde_json::to_string(&line).unwrap();
        file.push('\n');
    }
    std::fs::write(FILE, file).unwrap();
    fail(wrong, total);
}

#[tokio::test(flavor = "multi_thread")]
async fn replay() {
    let (all, tape, version) = recorded();
    for method in METHODS.iter() {
        let good = |c: &Case, a: &Answer| c.path == method.path && a.code == Code::Ok as i32;
        assert!(
            all.iter().any(|(c, a)| good(c, a)),
            "no recorded answer of {}",
            method.path
        );
    }
    let servers = serve(tape, version).await;
    fail(compare(&servers, &all).await, all.len());
}

/// Every message that a transaction can hold, each empty and filled, and some
/// JSON that people may write, from `testdata/messages/main.go`.
#[test]
fn messages_match_go() {
    let body = POOL.get_message_by_name("cosmos.tx.v1beta1.TxBody").unwrap();
    let decode = |v: &Value| v.as_str().map(|v| BASE64_STANDARD.decode(v).unwrap());
    let (mut wrong, mut total) = (Vec::new(), 0);
    for line in include_str!("../testdata/messages.jsonl").lines() {
        let go: Value = serde_json::from_str(line).unwrap();
        total += 1;
        if let Some(bytes) = decode(&go["body"]) {
            let ours = to_json(&body, &bytes);
            if ours.as_deref().ok() != go["json"].as_str() {
                wrong.push(format!("{}\n  go   {}\n  ours {ours:?}", go["type"], go["json"]));
            }
        }
        let Some(json) = go["json"].as_str() else { continue };
        let (ours, go_read) = (from_json(&body, json), decode(&go["read"]));
        if ours.as_ref().ok() != go_read.as_ref() {
            let hex = |b: &Vec<u8>| hex::encode(b);
            let (go_read, ours) = (go_read.as_ref().map(hex), ours.as_ref().map(hex));
            let error = &go["read_error"];
            wrong.push(format!("{} {json}\n  go   {go_read:?} {error}\n  ours {ours:?}", go["type"]));
        }
    }
    fail(wrong, total);
}

/// The recorded transactions, from the JSON of REST to the bytes on the chain.
#[test]
fn reads_whole_transactions() {
    let (all, ..) = recorded();
    let tx = POOL.get_message_by_name("cosmos.tx.v1beta1.Tx").unwrap();
    let raw: Vec<Vec<u8>> = all
        .iter()
        .filter(|(c, a)| c.path.ends_with("Service/GetTx") && a.code == 0)
        .map(|(_, a)| {
            let reply = BASE64_STANDARD.decode(&a.body).unwrap();
            GetTxResponse::decode(&reply[..]).unwrap().tx.to_vec()
        })
        .collect();
    assert_eq!(raw.len(), 9);
    let mut changed = 0;
    for raw in raw {
        let json = to_json(&tx, &raw).unwrap();
        let read = from_json(&tx, &json).unwrap();
        assert_eq!(to_json(&tx, &read).unwrap(), json);
        // Go too removes the spaces that these contract messages had.
        changed += usize::from(read != raw);
    }
    assert_eq!(changed, 2, "instantiate and execute");
}
