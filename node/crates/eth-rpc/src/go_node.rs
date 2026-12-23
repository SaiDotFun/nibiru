//! A temporary [`ChainBackend`] over the BFT RPC of a Go node, with only what
//! the Ethereum methods call. `node/crates/rpc` will have the complete one.

use std::sync::Arc;
use std::time::Duration;

use base64::prelude::{Engine, BASE64_STANDARD};
use nibiru_bft_state::CommittedBlock;
use nibiru_bft_types::proto::{abci, p2p};
use nibiru_bft_types::{
    Block, BlockId, BlockMeta, Bytes, Commit, ConsensusParams, Evidence, Hash,
    Header, PartSetHeader, PublicKey, Time, Validator, Version,
};
use nibiru_node_rpc::{
    ChainBackend, Error, FoundCommit, Heights, Mempool, NodeStatus, Result,
};
use serde::de::{DeserializeOwned, Error as _};
use serde::{Deserialize, Deserializer};
use serde_json::value::RawValue;
use serde_json::{json, Value};
use time::format_description::well_known::Rfc3339;
use time::OffsetDateTime;
use tokio::sync::broadcast;

/// Larger than any response to a call this client makes.
const MAX_RESPONSE: u64 = 256 << 20;
const IDLE_CONNECTIONS: usize = 64;

pub struct GoNode {
    http: ureq::Agent,
    url: String,
}

impl GoNode {
    /// `url` is the BFT RPC address, such as `http://127.0.0.1:26657`.
    pub fn new(url: impl Into<String>) -> Self {
        let config = ureq::Agent::config_builder()
            .timeout_global(Some(Duration::from_secs(30)))
            .max_idle_connections(IDLE_CONNECTIONS)
            .max_idle_connections_per_host(IDLE_CONNECTIONS)
            // A node reports errors as JSON whatever the HTTP status.
            .http_status_as_error(false)
            .build();
        Self {
            http: config.into(),
            url: url.into(),
        }
    }

    fn call<T: DeserializeOwned>(
        &self,
        method: &str,
        params: Value,
    ) -> Result<T> {
        let fail = |e: &dyn std::fmt::Display| {
            Error(format!("node request {method} failed: {e}"))
        };
        let request =
            json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": params});
        let mut response = self
            .http
            .post(&self.url)
            .send_json(&request)
            .map_err(|e| fail(&e))?;
        let status = response.status();
        let body = response
            .body_mut()
            .with_config()
            .limit(MAX_RESPONSE)
            .read_to_vec()
            .map_err(|e| fail(&e))?;
        let reply: Reply<T> = serde_json::from_slice(&body)
            .map_err(|e| fail(&format!("HTTP {status}: {e}")))?;
        match (reply.error, reply.result) {
            (Some(e), _) if e.data.is_empty() => Err(Error(e.message)),
            (Some(e), _) => Err(Error(e.data)),
            (None, Some(result)) => Ok(result),
            (None, None) => Err(fail(&"no result")),
        }
    }
}

/// A Go node reports a height it does not have as an error.
fn at_height<T>(result: Result<T>) -> Result<Option<T>> {
    match result {
        Err(Error(e)) if e.contains("must be less than or equal to")
            || e.contains("is not available")
            || e.contains("could not find results") => Ok(None),
        other => other.map(Some),
    }
}

fn unsupported<T>() -> Result<T> {
    Err(Error("not supported in front of a Go node".into()))
}

impl ChainBackend for GoNode {
    fn heights(&self) -> Result<Heights> {
        let s: StatusReply = self.call("status", json!({}))?;
        Ok(Heights {
            base: s.sync_info.earliest_block_height,
            latest: s.sync_info.latest_block_height,
        })
    }

    fn meta(&self, height: i64) -> Result<Option<BlockMeta>> {
        let at = height.to_string();
        let params = json!({"minHeight": at, "maxHeight": at});
        let list = at_height(self.call::<BlockList>("blockchain", params))?;
        let metas = list.map_or(vec![], |l| l.block_metas);
        Ok(metas.into_iter().next().map(|m| BlockMeta {
            block_id: m.block_id.into(),
            block_size: m.block_size,
            header: m.header.into(),
            num_txs: m.num_txs,
        }))
    }

    /// Without the evidence and the last commit.
    fn block(&self, height: i64) -> Result<Option<(BlockId, Block)>> {
        let params = json!({"height": height.to_string()});
        let reply = at_height(self.call::<BlockReply>("block", params))?;
        Ok(reply.and_then(|r| {
            let block = r.block?;
            let block = Block {
                header: block.header.into(),
                txs: block.data.txs.into_iter().map(|t| t.0.into()).collect(),
                evidence: vec![],
                last_commit: Commit::default(),
            };
            Some((r.block_id.into(), block))
        }))
    }

    fn height_of(&self, block_hash: &[u8]) -> Result<Option<i64>> {
        let params = json!({"hash": BASE64_STANDARD.encode(block_hash)});
        let reply: BlockReply = self.call("block_by_hash", params)?;
        Ok(reply.block.map(|b| b.header.height))
    }

    fn results(
        &self,
        height: i64,
    ) -> Result<Option<Arc<abci::ResponseFinalizeBlock>>> {
        let params = json!({"height": height.to_string()});
        let reply =
            at_height(self.call::<ResultsReply>("block_results", params))?;
        Ok(reply.map(|r| {
            let txs = r.txs_results.unwrap_or_default();
            Arc::new(abci::ResponseFinalizeBlock {
                tx_results: txs.into_iter().map(Into::into).collect(),
                events: events(r.finalize_block_events),
                ..Default::default()
            })
        }))
    }

    fn consensus_params(&self, height: i64) -> Result<Option<ConsensusParams>> {
        let params = json!({"height": height.to_string()});
        let reply =
            at_height(self.call::<ParamsReply>("consensus_params", params))?;
        Ok(reply.map(|r| {
            let mut params = ConsensusParams::default();
            params.block.max_gas = r.consensus_params.block.max_gas;
            params
        }))
    }

    fn status(&self) -> Result<NodeStatus> {
        let s: StatusReply = self.call("status", json!({}))?;
        let key: [u8; 32] = s.validator_info.pub_key.value.0[..]
            .try_into()
            .map_err(|_| Error("the node has no Ed25519 key".into()))?;
        Ok(NodeStatus {
            node_info: p2p::DefaultNodeInfo {
                network: s.node_info.network,
                ..Default::default()
            },
            public_key: PublicKey(key),
            catching_up: s.sync_info.catching_up,
        })
    }

    fn peer_count(&self) -> Result<usize> {
        let info: NetInfo = self.call("net_info", json!({}))?;
        Ok(info.n_peers)
    }

    fn net_info(&self) -> Result<Box<RawValue>> {
        self.call("net_info", json!({}))
    }

    fn query(
        &self,
        request: abci::RequestQuery,
    ) -> Result<abci::ResponseQuery> {
        let params = json!({
            "path": request.path,
            "data": hex::encode(&request.data),
            "height": request.height.to_string(),
            "prove": request.prove,
        });
        let r = self.call::<QueryReply>("abci_query", params)?.response;
        Ok(abci::ResponseQuery {
            code: r.code,
            log: r.log,
            value: r.value.unwrap_or_default().0.into(),
            height: r.height,
            codespace: r.codespace,
            ..Default::default()
        })
    }

    fn broadcast_tx(&self, tx: Bytes) -> Result<abci::ResponseCheckTx> {
        let params = json!({"tx": BASE64_STANDARD.encode(tx)});
        let r: CheckTxReply = self.call("broadcast_tx_sync", params)?;
        Ok(abci::ResponseCheckTx {
            code: r.code,
            log: r.log,
            codespace: r.codespace,
            ..Default::default()
        })
    }

    fn mempool(&self, limit: usize) -> Result<Mempool> {
        let params = json!({"limit": limit.to_string()});
        let r: MempoolReply = self.call("unconfirmed_txs", params)?;
        let txs = r.txs.unwrap_or_default();
        Ok(Mempool {
            count: r.total,
            bytes: r.total_bytes,
            txs: txs.into_iter().map(|t| t.0.into()).collect(),
        })
    }

    fn height_of_eth_tx(&self, eth_hash: &[u8; 32]) -> Result<Option<i64>> {
        let hash = hex::encode(eth_hash);
        let params = json!({
            "query": format!("pending_ethereum_tx.eth_hash='0x{hash}'"),
            "prove": false,
            "page": "1",
            "per_page": "1",
            "order_by": "asc",
        });
        let found: SearchReply = self.call("tx_search", params)?;
        Ok(found.txs.first().map(|t| t.height))
    }

    /// Never sends a block.
    fn subscribe(&self) -> broadcast::Receiver<Arc<CommittedBlock>> {
        broadcast::channel(1).1
    }

    fn commit(&self, _: i64) -> Result<Option<FoundCommit>> {
        unsupported()
    }
    fn validators(&self, _: i64) -> Result<Option<Vec<Validator>>> {
        unsupported()
    }
    fn genesis(&self) -> Result<Arc<RawValue>> {
        unsupported()
    }
    fn consensus_state(&self) -> Result<Box<RawValue>> {
        unsupported()
    }
    fn dump_consensus_state(&self) -> Result<Box<RawValue>> {
        unsupported()
    }
    fn app_info(&self) -> Result<abci::ResponseInfo> {
        unsupported()
    }
    fn check_tx(&self, _: Bytes) -> Result<abci::ResponseCheckTx> {
        unsupported()
    }
    fn broadcast_tx_async(&self, _: Bytes) -> Result<()> {
        unsupported()
    }
    fn tx(&self, _: &[u8]) -> Result<Option<abci::TxResult>> {
        unsupported()
    }
    fn broadcast_evidence(&self, _: Evidence) -> Result<Hash> {
        unsupported()
    }
}

// The JSON of the BFT RPC: 64-bit integers are strings, hashes are hex and
// other bytes are base64.

#[derive(Deserialize)]
struct Reply<T> {
    result: Option<T>,
    error: Option<ReplyError>,
}

#[derive(Deserialize)]
struct ReplyError {
    message: String,
    #[serde(default)]
    data: String,
}

fn number<'de, D: Deserializer<'de>, T: std::str::FromStr>(
    d: D,
) -> std::result::Result<T, D::Error> {
    let s = String::deserialize(d)?;
    s.parse().map_err(|_| D::Error::custom("invalid integer"))
}

fn hex_bytes<'de, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<Vec<u8>, D::Error> {
    hex::decode(String::deserialize(d)?).map_err(D::Error::custom)
}

#[derive(Default)]
struct Base64(Vec<u8>);

impl<'de> Deserialize<'de> for Base64 {
    fn deserialize<D: Deserializer<'de>>(
        d: D,
    ) -> std::result::Result<Self, D::Error> {
        BASE64_STANDARD
            .decode(String::deserialize(d)?)
            .map(Self)
            .map_err(D::Error::custom)
    }
}

#[derive(Deserialize)]
struct StatusReply {
    node_info: NodeInfo,
    sync_info: SyncInfo,
    validator_info: ValidatorInfo,
}

#[derive(Deserialize)]
struct ValidatorInfo {
    pub_key: KeyJson,
}

#[derive(Deserialize)]
struct KeyJson {
    value: Base64,
}

#[derive(Deserialize)]
struct NodeInfo {
    network: String,
}

#[derive(Deserialize)]
struct SyncInfo {
    catching_up: bool,
    #[serde(deserialize_with = "number")]
    earliest_block_height: i64,
    #[serde(deserialize_with = "number")]
    latest_block_height: i64,
}

#[derive(Deserialize)]
struct NetInfo {
    #[serde(deserialize_with = "number")]
    n_peers: usize,
}

#[derive(Deserialize)]
struct BlockReply {
    block_id: BlockIdJson,
    block: Option<BlockJson>,
}

#[derive(Deserialize)]
struct BlockIdJson {
    #[serde(deserialize_with = "hex_bytes")]
    hash: Vec<u8>,
    parts: PartsJson,
}

#[derive(Deserialize)]
struct PartsJson {
    total: u32,
    #[serde(deserialize_with = "hex_bytes")]
    hash: Vec<u8>,
}

#[derive(Deserialize)]
struct BlockJson {
    header: HeaderJson,
    data: DataJson,
}

#[derive(Deserialize)]
struct DataJson {
    txs: Vec<Base64>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct VersionJson {
    #[serde(deserialize_with = "number")]
    block: u64,
    #[serde(deserialize_with = "number")]
    app: u64,
}

#[derive(Deserialize)]
struct HeaderJson {
    version: VersionJson,
    chain_id: String,
    #[serde(deserialize_with = "number")]
    height: i64,
    #[serde(deserialize_with = "timestamp")]
    time: Time,
    last_block_id: BlockIdJson,
    #[serde(deserialize_with = "hex_bytes")]
    last_commit_hash: Vec<u8>,
    #[serde(deserialize_with = "hex_bytes")]
    data_hash: Vec<u8>,
    #[serde(deserialize_with = "hex_bytes")]
    validators_hash: Vec<u8>,
    #[serde(deserialize_with = "hex_bytes")]
    next_validators_hash: Vec<u8>,
    #[serde(deserialize_with = "hex_bytes")]
    consensus_hash: Vec<u8>,
    #[serde(deserialize_with = "hex_bytes")]
    app_hash: Vec<u8>,
    #[serde(deserialize_with = "hex_bytes")]
    last_results_hash: Vec<u8>,
    #[serde(deserialize_with = "hex_bytes")]
    evidence_hash: Vec<u8>,
    #[serde(deserialize_with = "hex_bytes")]
    proposer_address: Vec<u8>,
}

fn timestamp<'de, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<Time, D::Error> {
    let t = OffsetDateTime::parse(&String::deserialize(d)?, &Rfc3339)
        .map_err(D::Error::custom)?;
    Time::new(t.unix_timestamp(), t.nanosecond() as i32)
        .map_err(D::Error::custom)
}

impl From<BlockIdJson> for BlockId {
    fn from(id: BlockIdJson) -> Self {
        Self {
            hash: id.hash.into(),
            parts: PartSetHeader {
                total: id.parts.total,
                hash: id.parts.hash.into(),
            },
        }
    }
}

impl From<HeaderJson> for Header {
    fn from(h: HeaderJson) -> Self {
        Self {
            version: Version {
                block: h.version.block,
                app: h.version.app,
            },
            chain_id: h.chain_id.into(),
            height: h.height,
            time: h.time,
            last_block_id: h.last_block_id.into(),
            last_commit_hash: h.last_commit_hash.into(),
            data_hash: h.data_hash.into(),
            validators_hash: h.validators_hash.into(),
            next_validators_hash: h.next_validators_hash.into(),
            consensus_hash: h.consensus_hash.into(),
            app_hash: h.app_hash.into(),
            last_results_hash: h.last_results_hash.into(),
            evidence_hash: h.evidence_hash.into(),
            proposer_address: h.proposer_address.into(),
        }
    }
}

#[derive(Deserialize)]
struct BlockList {
    block_metas: Vec<MetaJson>,
}

#[derive(Deserialize)]
struct MetaJson {
    block_id: BlockIdJson,
    #[serde(deserialize_with = "number")]
    block_size: i64,
    header: HeaderJson,
    #[serde(deserialize_with = "number")]
    num_txs: i64,
}

#[derive(Deserialize)]
struct ResultsReply {
    txs_results: Option<Vec<TxResultJson>>,
    #[serde(default)]
    finalize_block_events: Option<Vec<EventJson>>,
}

#[derive(Deserialize)]
struct TxResultJson {
    code: u32,
    #[serde(default)]
    data: Option<Base64>,
    #[serde(default)]
    log: String,
    #[serde(default)]
    info: String,
    #[serde(deserialize_with = "number")]
    gas_wanted: i64,
    #[serde(deserialize_with = "number")]
    gas_used: i64,
    #[serde(default)]
    events: Option<Vec<EventJson>>,
    #[serde(default)]
    codespace: String,
}

impl From<TxResultJson> for abci::ExecTxResult {
    fn from(r: TxResultJson) -> Self {
        Self {
            code: r.code,
            data: r.data.unwrap_or_default().0.into(),
            log: r.log,
            info: r.info,
            gas_wanted: r.gas_wanted,
            gas_used: r.gas_used,
            events: events(r.events),
            codespace: r.codespace,
        }
    }
}

#[derive(Deserialize)]
struct EventJson {
    #[serde(rename = "type")]
    kind: String,
    #[serde(default)]
    attributes: Option<Vec<AttributeJson>>,
}

#[derive(Deserialize)]
struct AttributeJson {
    key: String,
    #[serde(default)]
    value: Option<String>,
    #[serde(default)]
    index: bool,
}

fn events(list: Option<Vec<EventJson>>) -> Vec<abci::Event> {
    let attribute = |a: AttributeJson| abci::EventAttribute {
        key: a.key,
        value: a.value.unwrap_or_default(),
        index: a.index,
    };
    list.unwrap_or_default()
        .into_iter()
        .map(|e| abci::Event {
            r#type: e.kind,
            attributes: e
                .attributes
                .unwrap_or_default()
                .into_iter()
                .map(attribute)
                .collect(),
        })
        .collect()
}

#[derive(Deserialize)]
struct ParamsReply {
    consensus_params: ParamsJson,
}

#[derive(Deserialize)]
struct ParamsJson {
    block: BlockParamsJson,
}

#[derive(Deserialize)]
struct BlockParamsJson {
    #[serde(deserialize_with = "number")]
    max_gas: i64,
}

#[derive(Deserialize)]
struct MempoolReply {
    #[serde(deserialize_with = "number")]
    total: usize,
    #[serde(deserialize_with = "number")]
    total_bytes: usize,
    txs: Option<Vec<Base64>>,
}

#[derive(Deserialize)]
struct SearchReply {
    txs: Vec<FoundTx>,
}

#[derive(Deserialize)]
struct FoundTx {
    #[serde(deserialize_with = "number")]
    height: i64,
}

#[derive(Deserialize)]
struct CheckTxReply {
    code: u32,
    #[serde(default)]
    codespace: String,
    #[serde(default)]
    log: String,
}

#[derive(Deserialize)]
struct QueryReply {
    response: QueryResponse,
}

#[derive(Deserialize)]
struct QueryResponse {
    code: u32,
    #[serde(default)]
    log: String,
    #[serde(default)]
    value: Option<Base64>,
    #[serde(deserialize_with = "number")]
    height: i64,
    #[serde(default)]
    codespace: String,
}
