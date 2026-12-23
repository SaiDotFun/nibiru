//! A [`ChainBackend`] over the RPC of a running Go node.

use std::collections::HashMap;
use std::sync::atomic::AtomicBool;
use std::sync::{Arc, OnceLock};
use std::time::{Duration, Instant};

use base64::{prelude::BASE64_STANDARD, Engine};
use nibiru_bft_state::CommittedBlock;
use nibiru_bft_types::proto::abci;
use nibiru_bft_types::*;
use serde::de::DeserializeOwned;
use serde::Deserialize;
use serde_json::value::RawValue;
use serde_json::{from_str, json, Map, Value};
use tokio::sync::broadcast;

use crate::json::{go, Go};
use crate::jsonrpc::encode;
use crate::results::*;
use crate::{
    Args, ChainBackend, Error, Failure, FoundCommit, Heights, Mempool,
    NodeStatus, Result, Search,
};

/// Longest wait for the Go node. It gives up on a request after 10 seconds.
const TIMEOUT: Duration = Duration::from_secs(30);
/// Fits a genesis chunk and the largest block, both in base64.
const MAX_RESPONSE: u64 = 256 << 20;
const POLL: Duration = Duration::from_millis(100);
const EVIDENCE_REFUSED: &str = "failed to add evidence: ";
/// Blocks that a slow subscriber may be behind.
const BLOCK_BUFFER: usize = 64;

pub struct GoNode {
    client: Arc<Client>,
    genesis: OnceLock<Arc<RawValue>>,
    blocks: broadcast::Sender<Arc<CommittedBlock>>,
}

impl GoNode {
    /// `url` is the node's RPC address, such as `http://127.0.0.1:26657`. Fails
    /// if it does not answer. HTTPS is not supported.
    pub fn connect(url: &str) -> Result<Self> {
        let agent = ureq::Agent::config_builder()
            .http_status_as_error(false)
            .timeout_global(Some(TIMEOUT))
            .build();
        let client = Arc::new(Client {
            url: url.into(),
            agent: agent.into(),
        });
        let latest = client.heights()?.latest;
        let (blocks, _) = broadcast::channel(BLOCK_BUFFER);
        let (from, to) = (Arc::downgrade(&client), blocks.clone());
        std::thread::spawn(move || {
            let mut next = latest + 1;
            // Ends with the `GoNode`.
            while let Some(client) = from.upgrade() {
                client.follow(&mut next, &to);
                drop(client);
                // shortcut: a block arrives up to POLL late, subscribe over
                // WebSocket if that matters.
                std::thread::sleep(POLL);
            }
        });
        Ok(Self {
            client,
            genesis: OnceLock::new(),
            blocks,
        })
    }

    /// Calls any method of the Go node. `params` is an object with its
    /// arguments, and the result is what the node wrote.
    pub fn call(&self, method: &str, params: Value) -> Result<Box<RawValue>> {
        self.client.call(method, params)
    }
}

struct Client {
    url: String,
    agent: ureq::Agent,
}

impl Client {
    fn call<T: DeserializeOwned>(
        &self,
        method: &str,
        params: Value,
    ) -> Result<T> {
        let call = json!({
            "jsonrpc": "2.0", "id": 1, "method": method, "params": params,
        });
        let sent = self
            .agent
            .post(&self.url)
            .header("Content-Type", "application/json")
            .send(call.to_string());
        self.read(method, sent)
    }

    fn call_uri<T: DeserializeOwned>(
        &self,
        method: &str,
        args: &HashMap<String, String>,
    ) -> Result<T> {
        let sent = self
            .agent
            .get(format!("{}/{method}", self.url))
            .query_pairs(args)
            .call();
        self.read(method, sent)
    }

    fn read<T: DeserializeOwned>(
        &self,
        method: &str,
        response: std::result::Result<
            ureq::http::Response<ureq::Body>,
            ureq::Error,
        >,
    ) -> Result<T> {
        #[derive(Deserialize)]
        struct Reply {
            #[serde(default)]
            result: Option<Box<RawValue>>,
            error: Option<GoError>,
        }
        #[derive(Deserialize)]
        struct GoError {
            message: String,
            #[serde(default)]
            data: Value,
        }
        let failed = |e: &dyn std::fmt::Display| {
            Error(format!("{method} on the Go node failed: {e}"))
        };
        let mut response = response.map_err(|e| failed(&e))?;
        let body = response
            .body_mut()
            .with_config()
            .limit(MAX_RESPONSE)
            .read_to_vec()
            .map_err(|e| failed(&e))?;
        let reply: Reply =
            serde_json::from_slice(&body).map_err(|e| failed(&e))?;
        if let Some(e) = reply.error {
            return Err(Error(match e.data {
                Value::Null => e.message,
                Value::String(why) => why,
                why => format!("{}: {why}", e.message),
            }));
        }
        // Go leaves out the result of a commit that it does not have.
        let result = reply.result.as_ref().map_or("null", |r| r.get());
        serde_json::from_str(result).map_err(|e| failed(&e))
    }

    fn heights(&self) -> Result<Heights> {
        let status: Status = self.call("status", json!({}))?;
        Ok(Heights {
            base: status.sync_info.earliest_block_height,
            latest: status.sync_info.latest_block_height,
        })
    }

    fn block(&self, height: i64) -> Result<Option<(BlockId, Block)>> {
        let found: Option<FoundBlock> = known(self.call("block", at(height)))?;
        Ok(found.and_then(|f| Some((f.block_id, f.block?))))
    }

    fn results(
        &self,
        height: i64,
    ) -> Result<Option<Arc<abci::ResponseFinalizeBlock>>> {
        let results: Option<BlockResults> =
            known(self.call("block_results", at(height)))?;
        Ok(results.map(|r| {
            Arc::new(abci::ResponseFinalizeBlock {
                events: r.finalize_block_events,
                tx_results: r.txs_results,
                validator_updates: r.validator_updates,
                consensus_param_updates: r.consensus_param_updates,
                app_hash: r.app_hash,
                // Not in the JSON.
                next_block_commit_wait: None,
            })
        }))
    }

    /// Sends the blocks from `next` on, or skips them if nobody listens. The
    /// results are there once the state is saved. After an error it tries again
    /// at the next poll.
    fn follow(
        &self,
        next: &mut i64,
        to: &broadcast::Sender<Arc<CommittedBlock>>,
    ) {
        let Ok(heights) = self.heights() else { return };
        if to.receiver_count() == 0 {
            *next = heights.latest + 1;
            return;
        }
        *next = heights.base.max(*next);
        while *next <= heights.latest {
            let Ok(Some((id, block))) = self.block(*next) else {
                return;
            };
            let Ok(Some(results)) = self.results(*next) else {
                return;
            };
            // Fails if the last listener just left.
            let _ = to.send(Arc::new(CommittedBlock {
                block: Arc::new(block),
                id,
                results,
            }));
            *next += 1;
        }
    }
}

fn at(height: i64) -> Value {
    json!({ "height": height.to_string() })
}

/// Turns the errors for an unknown height, hash or block into `None`.
fn known<T>(result: Result<T>) -> Result<Option<T>> {
    const UNKNOWN: [&str; 7] = [
        "height must be greater than 0",
        "must be less than or equal to the current blockchain height",
        "is not available, lowest height is",
        "can't be greater than max height",
        "heights must be non-negative",
        "could not find",
        ") not found",
    ];
    match result {
        Ok(value) => Ok(Some(value)),
        Err(e) if UNKNOWN.iter().any(|why| e.0.contains(why)) => Ok(None),
        Err(e) => Err(e),
    }
}

impl ChainBackend for GoNode {
    fn heights(&self) -> Result<Heights> {
        self.client.heights()
    }

    fn meta(&self, height: i64) -> Result<Option<BlockMeta>> {
        // Go reads 0 as "no limit".
        if height < 1 {
            return Ok(None);
        }
        let range = json!({
            "minHeight": height.to_string(), "maxHeight": height.to_string(),
        });
        let found: Option<Blockchain> =
            known(self.client.call("blockchain", range))?;
        Ok(found.and_then(|mut f| f.block_metas.pop().flatten()))
    }

    fn block(&self, height: i64) -> Result<Option<(BlockId, Block)>> {
        self.client.block(height)
    }

    fn height_of(&self, block_hash: &[u8]) -> Result<Option<i64>> {
        let hash = json!({ "hash": hex::encode(block_hash) });
        let found: FoundHeader = self.client.call("header_by_hash", hash)?;
        Ok(found.header.map(|h| h.height))
    }

    fn results(
        &self,
        height: i64,
    ) -> Result<Option<Arc<abci::ResponseFinalizeBlock>>> {
        self.client.results(height)
    }

    fn commit(&self, height: i64) -> Result<Option<FoundCommit>> {
        let found: Option<Option<CommitResult>> =
            known(self.client.call("commit", at(height)))?;
        Ok(found.flatten().and_then(|f| {
            Some(FoundCommit {
                commit: f.signed_header.commit?,
                canonical: f.canonical,
            })
        }))
    }

    fn subscribe(&self) -> broadcast::Receiver<Arc<CommittedBlock>> {
        self.blocks.subscribe()
    }

    fn validators(&self, height: i64) -> Result<Option<Vec<Validator>>> {
        let mut all = Vec::new();
        for page in 1.. {
            let params = json!({
                "height": height.to_string(),
                "page": page.to_string(),
                "per_page": "100",
            });
            let found: Option<Validators> =
                known(self.client.call("validators", params))?;
            let Some(found) = found else { return Ok(None) };
            let done = found.validators.is_empty();
            all.extend(found.validators);
            if done || all.len() >= found.total {
                break;
            }
        }
        Ok(Some(all))
    }

    fn consensus_params(&self, height: i64) -> Result<Option<ConsensusParams>> {
        let found: Option<Params> =
            known(self.client.call("consensus_params", at(height)))?;
        Ok(found.map(|f| f.consensus_params))
    }

    fn status(&self) -> Result<NodeStatus> {
        let status: Status = self.client.call("status", json!({}))?;
        Ok(NodeStatus {
            node_info: status.node_info,
            public_key: status.validator_info.pub_key,
            catching_up: status.sync_info.catching_up,
        })
    }

    fn genesis(&self) -> Result<Arc<RawValue>> {
        if let Some(genesis) = self.genesis.get() {
            return Ok(genesis.clone());
        }
        // Works for every size, unlike `genesis`.
        let bad = |e: &dyn std::fmt::Display| {
            Error(format!("the Go node sent a bad genesis chunk: {e}"))
        };
        let mut document = Vec::new();
        for chunk in 0.. {
            let params = json!({ "chunk": chunk.to_string() });
            let part: GenesisChunk =
                self.client.call("genesis_chunked", params)?;
            let data = BASE64_STANDARD.decode(part.data);
            document.extend(data.map_err(|e| bad(&e))?);
            if chunk + 1 >= part.total {
                break;
            }
        }
        let text = String::from_utf8(document).map_err(|e| bad(&e))?;
        let genesis = RawValue::from_string(text).map_err(|e| bad(&e))?;
        Ok(self.genesis.get_or_init(|| genesis.into()).clone())
    }

    fn peer_count(&self) -> Result<usize> {
        #[derive(Deserialize)]
        struct NetInfo {
            #[serde(with = "go")]
            n_peers: usize,
        }
        let info: NetInfo = self.client.call("net_info", json!({}))?;
        Ok(info.n_peers)
    }

    fn net_info(&self) -> Result<Box<RawValue>> {
        self.client.call("net_info", json!({}))
    }

    fn consensus_state(&self) -> Result<Box<RawValue>> {
        self.client.call("consensus_state", json!({}))
    }

    fn dump_consensus_state(&self) -> Result<Box<RawValue>> {
        self.client.call("dump_consensus_state", json!({}))
    }

    fn app_info(&self) -> Result<abci::ResponseInfo> {
        let info: AbciInfo = self.client.call("abci_info", json!({}))?;
        Ok(info.response)
    }

    fn query(&self, request: abci::RequestQuery) -> Result<abci::ResponseQuery> {
        let params = json!({
            "path": request.path,
            "data": hex::encode(&request.data),
            "height": request.height.to_string(),
            "prove": request.prove,
        });
        let found: AbciQuery = self.client.call("abci_query", params)?;
        Ok(found.response)
    }

    fn check_tx(&self, tx: Bytes) -> Result<abci::ResponseCheckTx> {
        let checked: Go<_> = self.client.call("check_tx", with_tx(&tx))?;
        Ok(checked.0)
    }

    /// The Go node does not send the gas, the events or the priority.
    fn broadcast_tx(&self, tx: Bytes) -> Result<abci::ResponseCheckTx> {
        let sent: BroadcastTx =
            self.client.call("broadcast_tx_sync", with_tx(&tx))?;
        Ok(abci::ResponseCheckTx {
            code: sent.code,
            data: sent.data,
            log: sent.log,
            codespace: sent.codespace,
            ..Default::default()
        })
    }

    fn broadcast_tx_async(&self, tx: Bytes) -> Result<()> {
        let _: BroadcastTx =
            self.client.call("broadcast_tx_async", with_tx(&tx))?;
        Ok(())
    }

    /// The Go node sends at most 100 transactions.
    fn mempool(&self, limit: usize) -> Result<Mempool> {
        let found: UnconfirmedTxs = match limit {
            0 => self.client.call("num_unconfirmed_txs", json!({}))?,
            _ => {
                let params = json!({ "limit": limit.to_string() });
                self.client.call("unconfirmed_txs", params)?
            }
        };
        let txs = found.txs.unwrap_or_default();
        Ok(Mempool {
            count: found.total,
            bytes: found.total_bytes,
            txs: txs.into_iter().map(|tx| tx.0).collect(),
        })
    }

    fn tx(&self, hash: &[u8]) -> Result<Option<abci::TxResult>> {
        let hash = json!({ "hash": BASE64_STANDARD.encode(hash) });
        let found: Option<FoundTx> = known(self.client.call("tx", hash))?;
        Ok(found.map(Into::into))
    }

    fn height_of_eth_tx(&self, eth_hash: &[u8; 32]) -> Result<Option<i64>> {
        let hash = hex::encode(eth_hash);
        let params = json!({
            "query": format!("pending_ethereum_tx.eth_hash='0x{hash}'"),
            "per_page": "1",
        });
        let found: TxSearch = self.client.call("tx_search", params)?;
        Ok(found.txs.first().map(|tx| tx.height))
    }

    fn broadcast_evidence(&self, evidence: Evidence) -> Result<Hash> {
        let params = json!({ "evidence": Go(evidence) });
        let sent: Result<BroadcastEvidence> =
            self.client.call("broadcast_evidence", params);
        // The server that uses this backend adds the prefix itself.
        let bare = |e: Error| match e.0.strip_prefix(EVIDENCE_REFUSED) {
            Some(why) => Error(why.into()),
            None => e,
        };
        sent.map(|s| s.hash).map_err(bare)
    }
}

/// Passes searches on, with the arguments as the client wrote them.
impl Search for GoNode {
    fn call(
        &self,
        method: &str,
        args: &Args,
        _deadline: Instant,
        _cancelled: &AtomicBool,
    ) -> std::result::Result<String, Failure> {
        let client = &self.client;
        let (result, prefix) = match args.uri {
            true => (client.call_uri(method, &args.values), "http params"),
            false => {
                let params: std::result::Result<Map<String, Value>, _> = args
                    .values
                    .iter()
                    .map(|(name, v)| Ok((name.clone(), from_str(v)?)))
                    .collect();
                let params = params
                    .map_err(|e: serde_json::Error| {
                        Failure::Params(e.to_string())
                    })?
                    .into();
                (client.call(method, params), "json params")
            }
        };
        let result: Result<Box<RawValue>> = result;
        let prefix = format!("error converting {prefix} to arguments: ");
        match result {
            Ok(result) => Ok(encode(&result)),
            Err(e) => Err(match e.0.strip_prefix(&prefix) {
                Some(why) => Failure::Params(why.into()),
                None => Failure::Call(e.0),
            }),
        }
    }
}

fn with_tx(tx: &[u8]) -> Value {
    json!({ "tx": BASE64_STANDARD.encode(tx) })
}

#[cfg(test)]
#[path = "go_node_test.rs"]
pub(crate) mod tests;
