use std::sync::Arc;

use nibiru_bft_state::CommittedBlock;
use nibiru_bft_types::proto::{abci, p2p};
use nibiru_bft_types::{
    Block, BlockId, BlockMeta, Bytes, Commit, ConsensusParams, Evidence, Hash,
    PublicKey, Validator,
};
use serde_json::value::RawValue;
use tokio::sync::broadcast;

/// The text is shown to clients, so it must not hold secrets.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Error(pub String);

impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
        f.write_str(&self.0)
    }
}

impl std::error::Error for Error {}

pub type Result<T> = std::result::Result<T, Error>;

/// What the RPC servers need from a node.
///
/// Every method may block on a disk, the application or a network. Call them
/// from a blocking thread, such as `tokio::task::spawn_blocking`.
///
/// Heights are exact: a server resolves "latest" with [`Self::heights`] first.
/// `Ok(None)` means that the node does not have that height, because it is in
/// the future or pruned.
pub trait ChainBackend: Send + Sync + 'static {
    // Blocks

    fn heights(&self) -> Result<Heights>;
    /// The header, the block ID, the encoded size and the number of
    /// transactions, without reading the block.
    fn meta(&self, height: i64) -> Result<Option<BlockMeta>>;
    fn block(&self, height: i64) -> Result<Option<(BlockId, Block)>>;
    fn height_of(&self, block_hash: &[u8]) -> Result<Option<i64>>;
    fn results(
        &self,
        height: i64,
    ) -> Result<Option<Arc<abci::ResponseFinalizeBlock>>>;
    fn commit(&self, height: i64) -> Result<Option<FoundCommit>>;

    /// Blocks from now on, each after its state is saved. A receiver that falls
    /// behind gets `Lagged` and reads the missing blocks with [`Self::block`]
    /// and [`Self::results`].
    fn subscribe(&self) -> broadcast::Receiver<Arc<CommittedBlock>>;

    // Consensus state

    /// In canonical order. Known up to one height after the last block.
    fn validators(&self, height: i64) -> Result<Option<Vec<Validator>>>;
    fn consensus_params(&self, height: i64) -> Result<Option<ConsensusParams>>;
    fn status(&self) -> Result<NodeStatus>;
    /// [`NodeStatus::catching_up`] alone.
    fn catching_up(&self) -> Result<bool> {
        Ok(self.status()?.catching_up)
    }
    /// The genesis document in the JSON form that Go writes.
    fn genesis(&self) -> Result<Arc<RawValue>>;
    /// Connected peers.
    fn peer_count(&self) -> Result<usize>;
    /// The result of `net_info`.
    fn net_info(&self) -> Result<Box<RawValue>>;
    fn consensus_state(&self) -> Result<Box<RawValue>>;
    fn dump_consensus_state(&self) -> Result<Box<RawValue>>;

    // Application

    fn app_info(&self) -> Result<abci::ResponseInfo>;
    /// The path and data go to the application unchanged, gRPC paths such as
    /// `/cosmos.tx.v1beta1.Service/Simulate` included. Height 0 is the latest,
    /// and the response has the height that was read. A failed query is an `Ok`
    /// with a code.
    fn query(&self, request: abci::RequestQuery) -> Result<abci::ResponseQuery>;

    // Transactions

    /// Runs the application's check without adding to the mempool.
    fn check_tx(&self, tx: Bytes) -> Result<abci::ResponseCheckTx>;
    /// Adds to the mempool and gossips. An error means that the mempool did not
    /// take it, for example because it is full or has it already. A transaction
    /// that the application rejects is an `Ok` with a code.
    fn broadcast_tx(&self, tx: Bytes) -> Result<abci::ResponseCheckTx>;
    /// Like [`Self::broadcast_tx`], but does not tell what the application
    /// answered. It may return before that.
    fn broadcast_tx_async(&self, tx: Bytes) -> Result<()>;
    /// The first `limit` waiting transactions, and the totals. As in Go, there
    /// may be one more than `limit`, unless it is 0.
    fn mempool(&self, limit: usize) -> Result<Mempool>;
    /// A committed transaction by its SHA-256 hash. Fails on a node without an
    /// index.
    fn tx(&self, hash: &[u8]) -> Result<Option<abci::TxResult>>;
    /// The block with an Ethereum transaction. Fails like [`Self::tx`].
    fn height_of_eth_tx(&self, eth_hash: &[u8; 32]) -> Result<Option<i64>>;
    fn broadcast_evidence(&self, evidence: Evidence) -> Result<Hash>;
}

/// The stored blocks. Both are 0 before the first block.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Heights {
    pub base: i64,
    pub latest: i64,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct FoundCommit {
    pub commit: Commit,
    /// Whether it is the commit in the next block. The commit of the last
    /// block is the one this node saw, and other nodes may have another.
    pub canonical: bool,
}

#[derive(Clone, Debug, PartialEq)]
pub struct NodeStatus {
    pub node_info: p2p::DefaultNodeInfo,
    /// The key this node signs with, whether or not it is a validator.
    pub public_key: PublicKey,
    /// In block sync or state sync, so the latest block is old.
    pub catching_up: bool,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Mempool {
    pub count: usize,
    pub bytes: usize,
    pub txs: Vec<Bytes>,
}
