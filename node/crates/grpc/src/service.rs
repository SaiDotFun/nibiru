//! Answers encoded requests, whichever server they came from.

use std::fmt::Write;
use std::sync::Arc;
use std::time::Duration;

use bech32::{ToBase32, Variant};
use bytes::Bytes;
use nibiru_bft_types::proto::{abci, p2p, types as pb};
use nibiru_node_rpc::ChainBackend;
use nibiru_std::proto::cosmos::base::abci::v1beta1::{AbciMessageLog, Attribute, StringEvent};
use nibiru_std::proto::cosmos::base::tendermint::v1beta1::{
    GetBlockByHeightRequest, GetSyncingResponse, VersionInfo,
};
use nibiru_std::proto::cosmos::tx::v1beta1::{BroadcastMode, BroadcastTxRequest, GetTxRequest};
use prost::Message;
use prost_types::Any;
use sha2::{Digest, Sha256};
use tokio::sync::Semaphore;
use tonic::{Code, Status};

use crate::json;
use crate::methods::{Method, Native};

/// Shared by both servers, so that they have one limit.
#[derive(Clone)]
pub struct Service {
    chain: Arc<dyn ChainBackend>,
    version: Arc<VersionInfo>,
    running: Arc<Semaphore>,
    timeout: Duration,
}

pub struct Reply {
    /// The encoded response message.
    pub body: Bytes,
    pub height: i64,
}

// Responses that hold consensus messages. `nibiru-std` has copies of those that
// must not be used, so the responses are declared here.

#[derive(Clone, PartialEq, Message)]
struct BlockResponse {
    #[prost(message, optional, tag = "1")]
    block_id: Option<pb::BlockId>,
    #[prost(message, optional, tag = "2")]
    block: Option<pb::Block>,
    /// Declared as `cosmos.base.tendermint.v1beta1.Block`. Its only difference
    /// is a proposer address in bech32, in the same field.
    #[prost(message, optional, tag = "3")]
    sdk_block: Option<pb::Block>,
}

#[derive(Clone, PartialEq, Message)]
pub(crate) struct NodeInfoResponse {
    #[prost(message, optional, tag = "1")]
    default_node_info: Option<p2p::DefaultNodeInfo>,
    #[prost(message, optional, tag = "2")]
    pub application_version: Option<VersionInfo>,
}

#[derive(Clone, PartialEq, Message)]
pub(crate) struct GetTxResponse {
    /// `TxRaw` and `Tx` have the same encoding, so this is the transaction.
    #[prost(bytes = "bytes", tag = "1")]
    pub tx: Bytes,
    #[prost(message, optional, tag = "2")]
    tx_response: Option<TxResponse>,
}

#[derive(Clone, PartialEq, Message)]
struct BroadcastTxResponse {
    #[prost(message, optional, tag = "1")]
    tx_response: Option<TxResponse>,
}

#[derive(Clone, PartialEq, Message)]
struct TxResponse {
    #[prost(int64, tag = "1")]
    height: i64,
    #[prost(string, tag = "2")]
    txhash: String,
    #[prost(string, tag = "3")]
    codespace: String,
    #[prost(uint32, tag = "4")]
    code: u32,
    #[prost(string, tag = "5")]
    data: String,
    #[prost(string, tag = "6")]
    raw_log: String,
    #[prost(message, repeated, tag = "7")]
    logs: Vec<AbciMessageLog>,
    #[prost(string, tag = "8")]
    info: String,
    #[prost(int64, tag = "9")]
    gas_wanted: i64,
    #[prost(int64, tag = "10")]
    gas_used: i64,
    #[prost(message, optional, tag = "11")]
    tx: Option<Any>,
    #[prost(string, tag = "12")]
    timestamp: String,
    #[prost(message, repeated, tag = "13")]
    events: Vec<abci::Event>,
}

impl Service {
    /// Runs at most `max_running` requests at a time and refuses the others.
    /// One that takes longer than `timeout` fails.
    pub fn new(
        chain: Arc<dyn ChainBackend>,
        version: VersionInfo,
        max_running: usize,
        timeout: Duration,
    ) -> Self {
        Self {
            chain,
            version: Arc::new(version),
            running: Arc::new(Semaphore::new(max_running)),
            timeout,
        }
    }

    pub(crate) fn timeout(&self) -> Duration {
        self.timeout
    }

    /// Answers a request on a blocking thread. The caller has read all of it, so
    /// a slow client holds no place.
    ///
    /// The backend cannot be interrupted, so a request that times out keeps its
    /// place until the backend returns. `finish` runs on the same thread.
    pub(crate) async fn run<T: Send + 'static>(
        &self,
        method: &'static Method,
        height: Option<String>,
        request: Bytes,
        finish: impl FnOnce(Reply) -> Result<T, Status> + Send + 'static,
    ) -> Result<T, Status> {
        let place = self
            .running
            .clone()
            .try_acquire_owned()
            .map_err(|_| Status::resource_exhausted("too many requests are running"))?;
        let service = self.clone();
        let work = tokio::task::spawn_blocking(move || {
            let _place = place;
            finish(service.call(method, request, height.as_deref())?)
        });
        match tokio::time::timeout(self.timeout, work).await {
            Ok(Ok(result)) => result,
            Ok(Err(_)) => Err(Status::internal("the request failed")),
            Err(_) => Err(Status::deadline_exceeded("the request took too long")),
        }
    }

    /// Answers one request. It may block. `height` is the header's text.
    pub fn call(
        &self,
        method: &Method,
        request: Bytes,
        height: Option<&str>,
    ) -> Result<Reply, Status> {
        let height = height.map_or(Ok(0), parse_height)?;
        let Some(native) = method.native else {
            return self.query(method, request, height);
        };
        let latest = self.chain.heights().map_err(unknown)?.latest;
        if height > latest {
            return Err(sdk_error(
                26,
                "invalid height",
                "cannot query with height in the future; please provide a valid height",
            ));
        }
        let body = match native {
            Native::GetTx => self.get_tx(decode(request)?)?.encode_to_vec(),
            Native::BroadcastTx => self.broadcast(decode(request)?)?.encode_to_vec(),
            Native::NodeInfo => NodeInfoResponse {
                default_node_info: Some(self.chain.status().map_err(unknown)?.node_info),
                application_version: Some((*self.version).clone()),
            }
            .encode_to_vec(),
            Native::Syncing => GetSyncingResponse {
                syncing: self.chain.status().map_err(unknown)?.catching_up,
            }
            .encode_to_vec(),
            Native::LatestBlock => self.block(latest)?.encode_to_vec(),
            Native::BlockByHeight => {
                let wanted = decode::<GetBlockByHeightRequest>(request)?.height;
                if wanted > latest {
                    return Err(Status::invalid_argument(
                        "requested block height is bigger then the chain length",
                    ));
                }
                self.block(wanted)?.encode_to_vec()
            }
        };
        let height = if height == 0 { latest } else { height };
        Ok(Reply { body: body.into(), height })
    }

    fn query(&self, method: &Method, request: Bytes, height: i64) -> Result<Reply, Status> {
        let response = self
            .chain
            .query(abci::RequestQuery {
                path: method.path.clone(),
                data: request,
                height,
                prove: false,
            })
            .map_err(unknown)?;
        if response.code != 0 {
            return Err(query_error(&method.path, &response));
        }
        Ok(Reply { body: response.value, height: response.height })
    }

    fn block(&self, height: i64) -> Result<BlockResponse, Status> {
        if height <= 0 {
            return Err(Status::unknown(format!(
                "height must be greater than 0, but got {height}"
            )));
        }
        let (id, block) = self
            .chain
            .block(height)
            .map_err(unknown)?
            .ok_or_else(|| Status::unknown(format!("height {height} is not available")))?;
        let block = pb::Block::from(&block);
        let mut sdk_block = block.clone();
        if let Some(header) = &mut sdk_block.header {
            let address = header.proposer_address.to_base32();
            let address = bech32::encode("nibivalcons", address, Variant::Bech32)
                .expect("the prefix is valid");
            header.proposer_address = address.into();
        }
        Ok(BlockResponse {
            block_id: Some((&id).into()),
            block: Some(block),
            sdk_block: Some(sdk_block),
        })
    }

    fn get_tx(&self, request: GetTxRequest) -> Result<GetTxResponse, Status> {
        if request.hash.is_empty() {
            return Err(Status::invalid_argument("tx hash cannot be empty"));
        }
        let missing = || Status::not_found(format!("tx not found: {}", request.hash));
        let hash = decode_hex(&request.hash)?;
        let found = self.chain.tx(&hash).map_err(unknown)?.ok_or_else(missing)?;
        // A block may hold bytes that are not a transaction.
        nibiru_node_tx::decode(&found.tx).map_err(unknown)?;
        let time = self
            .chain
            .meta(found.height)
            .map_err(unknown)?
            .ok_or_else(missing)?
            .header
            .time;
        let result = found.result.unwrap_or_default();
        let response = TxResponse {
            height: found.height,
            txhash: hex::encode_upper(Sha256::digest(&found.tx)),
            codespace: result.codespace,
            code: result.code,
            data: hex::encode_upper(&result.data),
            logs: parse_logs(&result.log),
            raw_log: result.log,
            info: result.info,
            gas_wanted: result.gas_wanted,
            gas_used: result.gas_used,
            tx: Some(Any {
                type_url: "/cosmos.tx.v1beta1.Tx".into(),
                value: found.tx.to_vec(),
            }),
            timestamp: json::date(time.seconds()).unwrap_or_default() + "Z",
            events: result.events,
        };
        Ok(GetTxResponse { tx: found.tx, tx_response: Some(response) })
    }

    fn broadcast(&self, request: BroadcastTxRequest) -> Result<BroadcastTxResponse, Status> {
        let tx = request.tx_bytes;
        if tx.is_empty() {
            return Err(Status::invalid_argument("invalid empty tx"));
        }
        let txhash = hex::encode_upper(Sha256::digest(&tx));
        let sent = match BroadcastMode::try_from(request.mode) {
            Ok(BroadcastMode::Sync) => self.chain.broadcast_tx(tx),
            Ok(BroadcastMode::Async) => {
                self.chain.broadcast_tx_async(tx).map(|()| Default::default())
            }
            _ => {
                return Err(Status::unknown(
                    "unsupported return type unspecified; supported types: sync, async",
                ))
            }
        };
        let response = match sent {
            Ok(checked) => TxResponse {
                txhash,
                codespace: checked.codespace,
                code: checked.code,
                data: hex::encode_upper(&checked.data),
                logs: parse_logs(&checked.log),
                raw_log: checked.log,
                ..Default::default()
            },
            Err(e) => {
                let text = e.to_string().to_lowercase();
                let refused = [
                    ("tx already exists in cache", 19),
                    ("mempool is full", 20),
                    ("tx too large", 21),
                ];
                let Some((_, code)) = refused.iter().find(|(t, _)| text.contains(t)) else {
                    return Err(unknown(e));
                };
                TxResponse {
                    txhash,
                    codespace: "sdk".into(),
                    code: *code,
                    ..Default::default()
                }
            }
        };
        Ok(BroadcastTxResponse { tx_response: Some(response) })
    }
}

fn unknown(e: impl std::fmt::Display) -> Status {
    Status::unknown(e.to_string())
}

fn decode<T: Message + Default>(request: Bytes) -> Result<T, Status> {
    T::decode(request).map_err(|e| Status::internal(format!("cannot read the request: {e}")))
}

/// The message Go gives a registered error: its code and text, then the detail.
fn sdk_error(code: u32, text: &str, detail: &str) -> Status {
    Status::unknown(format!("codespace sdk code {code}: {text}: {detail}"))
}

fn parse_height(text: &str) -> Result<i64, Status> {
    let height: i64 = text.parse().map_err(|_| {
        let detail = format!(
            "Baseapp.RegisterGRPCServer: invalid height header {HEADER:?}: \
             strconv.ParseInt: parsing {text:?}: invalid syntax",
            HEADER = crate::HEIGHT_HEADER,
        );
        sdk_error(18, "invalid request", &detail)
    })?;
    if height < 0 {
        return Err(sdk_error(
            18,
            "invalid request",
            "cannot query with height < 0; please provide a valid height",
        ));
    }
    Ok(height)
}

/// The Wasm module's errors for a query. sai-web compares the whole message to
/// tell an address without a contract from a failure.
const WASM_ERRORS: [(u32, &str); 2] =
    [(9, "query wasm contract failed"), (22, "no such contract")];

/// Undoes what Go's application does to a status on its way through an ABCI
/// query: it adds the text of an SDK error and replaces the code. An error of
/// the Wasm module loses its code there, and `WASM_ERRORS` puts it back.
fn query_error(path: &str, response: &abci::ResponseQuery) -> Status {
    let log = &response.log;
    if response.codespace != "sdk" {
        return Status::unknown(log);
    }
    let text = match response.code {
        4 => ": unauthorized",
        6 => ": unknown request",
        18 => ": invalid request",
        22 => ": key not found",
        _ => "",
    };
    let detail = log.strip_suffix(text).unwrap_or(log);
    if let Some((name, message)) = detail
        .strip_prefix("rpc error: code = ")
        .and_then(|rest| rest.split_once(" desc = "))
    {
        return Status::new(code_by_name(name), message);
    }
    if path.starts_with("/cosmwasm.wasm.v1.Query/") {
        for (code, text) in WASM_ERRORS {
            if let Some(detail) =
                detail.strip_suffix(text).and_then(|rest| rest.strip_suffix(": "))
            {
                return Status::unknown(format!(
                    "codespace wasm code {code}: {text}: {detail}"
                ));
            }
        }
    }
    match (response.code, detail.rsplit_once(": ")) {
        (22, _) => Status::not_found(detail),
        (42, _) => Status::aborted(log),
        (43, _) => Status::resource_exhausted(log),
        (6 | 18, _) => Status::unknown(detail),
        (code, Some((detail, text))) => sdk_error(code, text, detail),
        _ => Status::unknown(log),
    }
}

fn code_by_name(name: &str) -> Code {
    (0..17)
        .map(Code::from_i32)
        .find(|code| format!("{code:?}") == name)
        .unwrap_or(Code::Unknown)
}

fn decode_hex(text: &str) -> Result<Vec<u8>, Status> {
    if let Some(c) = text.chars().find(|c| !c.is_ascii_hexdigit()) {
        let mut message = format!("encoding/hex: invalid byte: U+{:04X}", c as u32);
        if !c.is_control() {
            write!(message, " '{c}'").expect("a string");
        }
        return Err(Status::unknown(message));
    }
    hex::decode(text).map_err(|_| Status::unknown("encoding/hex: odd length hex string"))
}

#[derive(serde::Deserialize)]
#[serde(default)]
#[derive(Default)]
struct LogJson {
    msg_index: u32,
    log: String,
    events: Vec<LogEvent>,
}

#[derive(serde::Deserialize, Default)]
#[serde(default)]
struct LogEvent {
    r#type: String,
    attributes: Vec<LogAttribute>,
}

#[derive(serde::Deserialize, Default)]
#[serde(default)]
struct LogAttribute {
    key: String,
    value: String,
}

/// The log of a transaction that succeeded is JSON. Others are plain text.
fn parse_logs(log: &str) -> Vec<AbciMessageLog> {
    let logs: Vec<LogJson> = serde_json::from_str(log).unwrap_or_default();
    let event = |e: LogEvent| StringEvent {
        r#type: e.r#type,
        attributes: e
            .attributes
            .into_iter()
            .map(|a| Attribute { key: a.key, value: a.value })
            .collect(),
    };
    logs.into_iter()
        .map(|l| AbciMessageLog {
            msg_index: l.msg_index,
            log: l.log,
            events: l.events.into_iter().map(event).collect(),
        })
        .collect()
}
