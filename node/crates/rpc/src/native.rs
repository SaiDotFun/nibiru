//! A [`ChainBackend`] over the stores of this node and its application.

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;

use nibiru_bft::TxPool;
use nibiru_bft_mempool::{Config as PoolConfig, Pool, Rejected};
use nibiru_bft_p2p::Switch;
use nibiru_bft_state::{CommittedBlock, Executor, Store};
use nibiru_bft_types::proto::{abci, p2p};
use nibiru_bft_types::*;
use nibiru_node_abci::Application;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;
use tokio::sync::broadcast;

use crate::json::{go, hex_upper};
use crate::jsonrpc::encode;
use crate::{
    peers, ChainBackend, Error, FoundCommit, Heights, Mempool, NodeStatus,
    Result,
};

const P2P_PROTOCOL: u64 = 8;
/// The CometBFT version that Go reports. CosmJS and the search feed choose their
/// decoder by it.
const BFT_VERSION: &str = "0.38.27";
const ABCI_VERSION: &str = "2.0.0";

/// Finds committed transactions. `None` means that no indexed block has it.
pub trait TxIndex: Send + Sync {
    /// By the SHA-256 hash of its bytes.
    fn tx(&self, hash: &[u8]) -> Result<Option<abci::TxResult>>;
    fn height_of_eth_tx(&self, eth_hash: &[u8; 32]) -> Result<Option<i64>>;
}

/// The parts of a running node that [`NativeNode`] reads.
pub struct Parts {
    pub store: Arc<Store>,
    pub executor: Arc<Executor>,
    pub app: Arc<dyn Application>,
    /// The pool that the executor updates. A node that only follows the chain
    /// has none, and then takes no transactions.
    pub pool: Option<Arc<Pool>>,
    pub pool_config: PoolConfig,
    /// Called when the application fails on a transaction for the pool. The
    /// node must stop then, and nothing else may notice.
    pub app_failed: Box<dyn Fn(&nibiru_node_types::Error) + Send + Sync>,
    /// The node's ID, addresses, channels and moniker. `status` adds the rest.
    /// CosmJS connects only if none of them is empty.
    pub node_info: p2p::DefaultNodeInfo,
    /// Where the node accepts peers. Empty if it does not.
    pub peer_listeners: Vec<String>,
    /// The connections to peers, if the node makes any.
    pub switch: Option<Switch>,
    /// The key that this node signs votes with.
    pub public_key: PublicKey,
    /// Whether the node is in block sync or state sync. The node sets it.
    pub catching_up: Arc<AtomicBool>,
    pub index: Option<Arc<dyn TxIndex>>,
}

/// This node, as the RPC servers see it.
///
/// The methods that need the consensus state machine fail, and without
/// an index those that look for a transaction.
pub struct NativeNode {
    parts: Parts,
    genesis: Arc<RawValue>,
    chain_id: String,
}

impl NativeNode {
    /// `genesis` is the genesis file, which the node has checked already with
    /// `nibiru_bft_state::Genesis`.
    pub fn new(parts: Parts, genesis: &[u8]) -> Result<Self> {
        let (chain_id, genesis) = genesis_document(genesis)?;
        Ok(Self {
            parts,
            genesis,
            chain_id,
        })
    }

    fn index(&self) -> Result<&dyn TxIndex> {
        let disabled = || Error("transaction indexing is disabled".into());
        self.parts.index.as_deref().ok_or_else(disabled)
    }

    fn pool(&self) -> Result<&Pool> {
        self.parts.pool.as_deref().ok_or_else(|| {
            let why = "this node only follows the chain and takes no \
                       transactions, so send them to another node";
            Error(why.into())
        })
    }

    fn add(
        &self,
        tx: Bytes,
    ) -> Result<std::result::Result<abci::ResponseCheckTx, Rejected>> {
        Ok(self.pool()?.check_tx(tx, None).inspect_err(|e| {
            if let Rejected::App(e) = e {
                (self.parts.app_failed)(e);
            }
        }))
    }

    /// Go's text, which wallets and the gRPC server look for.
    fn refusal(&self, e: Rejected, tx_bytes: usize) -> Error {
        let config = &self.parts.pool_config;
        Error(match e {
            Rejected::Full { txs, bytes } => format!(
                "mempool is full: number of txs {txs} (max: {}), total txs \
                 bytes {bytes} (max: {})",
                config.size, config.max_txs_bytes
            ),
            // The limit of the pool is on the bare transaction, the one of the
            // chain on its size in a block, which is larger.
            Rejected::TooLarge { size, max } if size == tx_bytes as i64 => {
                format!("Tx too large. Max size is {max}, but got {size}")
            }
            Rejected::TooLarge { size, max } => {
                format!("tx pre check: tx size is too big: {size}, max: {max}")
            }
            Rejected::Seen => "tx already exists in cache".into(),
            Rejected::Gas { wanted, .. } if wanted < 0 => {
                format!("gas wanted {wanted} is negative")
            }
            Rejected::Gas { wanted, max } => {
                format!("gas wanted {wanted} is greater than max gas {max}")
            }
            Rejected::App(e) => format!("appConn mempool: {e}"),
        })
    }
}

fn failed(e: impl std::fmt::Display) -> Error {
    Error(e.to_string())
}

fn missing<T>(what: &str) -> Result<T> {
    Err(Error(format!("this node does not serve {what} yet")))
}

impl ChainBackend for NativeNode {
    fn heights(&self) -> Result<Heights> {
        let store = &self.parts.store;
        Ok(Heights {
            base: store.base().map_err(failed)?,
            latest: store.height().map_err(failed)?,
        })
    }

    fn meta(&self, height: i64) -> Result<Option<BlockMeta>> {
        self.parts.store.meta(height).map_err(failed)
    }

    fn block(&self, height: i64) -> Result<Option<(BlockId, Block)>> {
        let Some(meta) = self.meta(height)? else {
            return Ok(None);
        };
        let block = self.parts.store.block(height).map_err(failed)?;
        Ok(block.map(|block| (meta.block_id, block)))
    }

    fn height_of(&self, block_hash: &[u8]) -> Result<Option<i64>> {
        self.parts.store.height_of(block_hash).map_err(failed)
    }

    fn results(
        &self,
        height: i64,
    ) -> Result<Option<Arc<abci::ResponseFinalizeBlock>>> {
        let results = self.parts.store.results(height).map_err(failed)?;
        Ok(results.map(Arc::new))
    }

    fn commit(&self, height: i64) -> Result<Option<FoundCommit>> {
        let store = &self.parts.store;
        // The first block carries an empty commit, for a height without a block.
        if self.meta(height)?.is_none() {
            return Ok(None);
        }
        // The next block may arrive between the two reads, so this does not
        // ask for the latest height first.
        if let Some(commit) = store.commit(height).map_err(failed)? {
            let canonical = true;
            return Ok(Some(FoundCommit { commit, canonical }));
        }
        let seen = store.seen_commit(height).map_err(failed)?;
        Ok(seen.map(|commit| FoundCommit {
            commit,
            canonical: false,
        }))
    }

    fn subscribe(&self) -> broadcast::Receiver<Arc<CommittedBlock>> {
        self.parts.executor.subscribe()
    }

    fn validators(&self, height: i64) -> Result<Option<Vec<Validator>>> {
        let set = self.parts.store.validators(height).map_err(failed)?;
        Ok(set.map(|set| set.validators().to_vec()))
    }

    fn consensus_params(&self, height: i64) -> Result<Option<ConsensusParams>> {
        self.parts.store.consensus_params(height).map_err(failed)
    }

    fn status(&self) -> Result<NodeStatus> {
        let state = self.parts.store.state().map_err(failed)?;
        let version = state.map(|s| s.version).unwrap_or(Version {
            block: BLOCK_PROTOCOL,
            app: 0,
        });
        let mut node_info = self.parts.node_info.clone();
        node_info.protocol_version = Some(p2p::ProtocolVersion {
            p2p: P2P_PROTOCOL,
            block: version.block,
            app: version.app,
        });
        node_info.network = self.chain_id.clone();
        node_info.version = BFT_VERSION.into();
        node_info.other.get_or_insert_default().tx_index =
            if self.parts.index.is_some() {
                "on"
            } else {
                "off"
            }
            .into();
        Ok(NodeStatus {
            node_info,
            public_key: self.parts.public_key,
            catching_up: self.catching_up()?,
        })
    }

    fn catching_up(&self) -> Result<bool> {
        Ok(self.parts.catching_up.load(Ordering::Relaxed))
    }

    fn genesis(&self) -> Result<Arc<RawValue>> {
        Ok(self.genesis.clone())
    }

    fn peer_count(&self) -> Result<usize> {
        Ok(self.parts.switch.as_ref().map_or(0, |s| s.peers().len()))
    }

    fn net_info(&self) -> Result<Box<RawValue>> {
        #[derive(Serialize)]
        struct NetInfo<'a> {
            listening: bool,
            listeners: &'a [String],
            #[serde(with = "go")]
            n_peers: usize,
            peers: Vec<peers::Peer>,
        }
        let switch = self.parts.switch.as_ref();
        let peers = switch.map_or(vec![], |switch| peers::list(switch));
        let listeners = &self.parts.peer_listeners;
        let info = encode(&NetInfo {
            listening: !listeners.is_empty(),
            listeners,
            n_peers: peers.len(),
            peers,
        });
        RawValue::from_string(info).map_err(failed)
    }

    fn consensus_state(&self) -> Result<Box<RawValue>> {
        missing("the consensus state")
    }

    fn dump_consensus_state(&self) -> Result<Box<RawValue>> {
        missing("the consensus state")
    }

    fn app_info(&self) -> Result<abci::ResponseInfo> {
        let request = abci::RequestInfo {
            version: env!("CARGO_PKG_VERSION").into(),
            block_version: BLOCK_PROTOCOL,
            p2p_version: P2P_PROTOCOL,
            abci_version: ABCI_VERSION.into(),
        };
        self.parts.app.info(request).map_err(failed)
    }

    fn query(&self, request: abci::RequestQuery) -> Result<abci::ResponseQuery> {
        // The application may return an error for a bad query. The ABCI server
        // turns it into the same response.
        Ok(self.parts.app.query(request).unwrap_or_else(|e| {
            abci::ResponseQuery {
                code: 1,
                codespace: "undefined".into(),
                log: e.to_string(),
                ..Default::default()
            }
        }))
    }

    fn check_tx(&self, tx: Bytes) -> Result<abci::ResponseCheckTx> {
        let request = abci::RequestCheckTx {
            tx,
            ..Default::default()
        };
        self.parts.app.check_tx(request).map_err(failed)
    }

    /// Go only logs that a transaction wants more gas than a block has, or that
    /// the pool filled up during the check, and answers as if it had taken it.
    /// This returns an error.
    fn broadcast_tx(&self, tx: Bytes) -> Result<abci::ResponseCheckTx> {
        let size = tx.len();
        self.add(tx)?.map_err(|e| self.refusal(e, size))
    }

    /// Waits for the application, like Go with an application in its process.
    fn broadcast_tx_async(&self, tx: Bytes) -> Result<()> {
        let size = tx.len();
        match self.add(tx)? {
            Ok(_) | Err(Rejected::Gas { .. }) => Ok(()),
            Err(e) => Err(self.refusal(e, size)),
        }
    }

    fn mempool(&self, limit: usize) -> Result<Mempool> {
        let Some(pool) = &self.parts.pool else {
            return Ok(Mempool::default());
        };
        let mut txs = Vec::new();
        if limit > 0 {
            txs = pool.reap(-1, -1);
            // One more than asked for, as in Go's `ReapMaxTxs`.
            txs.truncate(limit.saturating_add(1));
        }
        let (count, bytes) = pool.size();
        Ok(Mempool { count, bytes, txs })
    }

    fn tx(&self, hash: &[u8]) -> Result<Option<abci::TxResult>> {
        self.index()?.tx(hash)
    }

    fn height_of_eth_tx(&self, eth_hash: &[u8; 32]) -> Result<Option<i64>> {
        self.index()?.height_of_eth_tx(eth_hash)
    }

    fn broadcast_evidence(&self, _: Evidence) -> Result<Hash> {
        missing("evidence")
    }
}

/// The fields of Go's `GenesisDoc`, in its order.
#[derive(Deserialize, Serialize)]
struct GenesisDoc {
    #[serde(with = "go")]
    genesis_time: Time,
    chain_id: String,
    #[serde(with = "go", default)]
    initial_height: i64,
    #[serde(with = "go", default)]
    consensus_params: Option<ConsensusParams>,
    #[serde(
        default,
        deserialize_with = "list",
        skip_serializing_if = "Vec::is_empty"
    )]
    validators: Vec<GenesisValidator>,
    #[serde(with = "hex_upper", default)]
    app_hash: Bytes,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    app_state: Option<Box<RawValue>>,
}

#[derive(Deserialize, Serialize)]
struct GenesisValidator {
    #[serde(with = "hex_upper", default)]
    address: Bytes,
    #[serde(with = "go")]
    pub_key: PublicKey,
    #[serde(with = "go")]
    power: i64,
    #[serde(default)]
    name: String,
}

fn list<'de, D: serde::Deserializer<'de>>(
    d: D,
) -> std::result::Result<Vec<GenesisValidator>, D::Error> {
    Ok(Option::deserialize(d)?.unwrap_or_default())
}

/// The genesis file as Go writes it after reading it: with its defaults, in its
/// field order and without spaces. `genesis_chunked` sends these bytes. Also
/// returns the chain ID.
fn genesis_document(file: &[u8]) -> Result<(String, Arc<RawValue>)> {
    let bad = |e: serde_json::Error| Error(format!("genesis file: {e}"));
    let mut doc: GenesisDoc = serde_json::from_slice(file).map_err(bad)?;
    doc.initial_height = doc.initial_height.max(1);
    doc.consensus_params.get_or_insert_default();
    for v in &mut doc.validators {
        v.address = Bytes::copy_from_slice(&v.pub_key.address());
    }
    let compact = doc.app_state.map(|state| without_spaces(state.get()));
    doc.app_state = compact
        .map(RawValue::from_string)
        .transpose()
        .map_err(bad)?;
    let text = RawValue::from_string(encode(&doc)).map_err(bad)?;
    Ok((doc.chain_id, text.into()))
}

/// Drops the white space between the tokens of valid JSON.
fn without_spaces(json: &str) -> String {
    let (mut in_string, mut escaped) = (false, false);
    json.chars()
        .filter(|&c| {
            if in_string {
                in_string = escaped || c != '"';
                escaped = c == '\\' && !escaped;
                return true;
            }
            in_string = c == '"';
            !c.is_ascii_whitespace()
        })
        .collect()
}

#[cfg(test)]
#[path = "native_test.rs"]
pub(crate) mod tests;
