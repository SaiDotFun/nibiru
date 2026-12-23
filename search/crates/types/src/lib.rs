//! Records and interfaces shared by the search crates.

use serde::{Deserialize, Serialize};

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("storage: {0}")]
    Storage(String),
    #[error("source: {0}")]
    Source(String),
    /// The block does not link to the one already indexed.
    #[error("conflicting block at height {0}")]
    Conflict(u64),
    /// The query needs heights that are not indexed. Never return an empty
    /// result in place of this error.
    #[error("heights {from}..={to} are not indexed")]
    NotCovered { from: u64, to: u64 },
    #[error("invalid query: {0}")]
    Query(String),
}
pub type Result<T> = std::result::Result<T, Error>;

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Attribute {
    pub key: String,
    pub value: String,
    pub index: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Event {
    pub kind: String,
    pub attributes: Vec<Attribute>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct TxRecord {
    pub index: u32,
    pub hash: [u8; 32],
    pub bytes: Vec<u8>,
    pub code: u32,
    pub codespace: String,
    pub data: Vec<u8>,
    pub log: String,
    pub info: String,
    pub gas_wanted: i64,
    pub gas_used: i64,
    pub events: Vec<Event>,
}

/// One committed block with everything search needs, in canonical order.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct BlockRecord {
    pub chain_id: String,
    pub height: u64,
    pub time_unix_nanos: i64,
    pub hash: [u8; 32],
    pub parent_hash: [u8; 32],
    pub txs: Vec<TxRecord>,
    pub block_events: Vec<Event>,
}

/// Position of a match. `event` is `None` for a transaction-level match and
/// `tx` is `None` for a block event. Order is chain order.
#[derive(
    Clone,
    Copy,
    Debug,
    PartialEq,
    Eq,
    PartialOrd,
    Ord,
    Hash,
    Serialize,
    Deserialize,
)]
pub struct Position {
    pub height: u64,
    pub tx: Option<u32>,
    pub event: Option<u32>,
}

/// Where blocks come from. `fetch` returns a contiguous run starting at
/// `from`; it may be shorter than asked but never has gaps.
pub trait BlockSource {
    fn latest(&mut self) -> Result<u64>;
    fn fetch(&mut self, from: u64, max: usize) -> Result<Vec<BlockRecord>>;
}

/// Durable index. `append` commits records, indexes and coverage atomically
/// and is idempotent for the same height and hash.
pub trait SearchStore: Send + Sync {
    /// Inclusive ranges of indexed heights, ascending and non-adjacent.
    fn coverage(&self) -> Result<Vec<(u64, u64)>>;
    fn append(&self, blocks: &[BlockRecord]) -> Result<()>;
    /// Loads a transaction without its block.
    fn tx(&self, height: u64, index: u32) -> Result<Option<TxRecord>>;
    fn tx_by_hash(&self, hash: &[u8; 32]) -> Result<Option<(u64, TxRecord)>>;
    /// Streams positions whose event has `kind.key == value`, without loading
    /// receipts.
    fn positions<'a>(
        &'a self,
        kind: &str,
        key: &str,
        value: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<Box<dyn Iterator<Item = Result<Position>> + 'a>>;
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn positions_sort_in_chain_order() {
        let p = |height, tx, event| Position { height, tx, event };
        let mut v = [
            p(2, None, Some(0)),
            p(1, Some(1), Some(0)),
            p(1, Some(0), Some(9)),
        ];
        v.sort();
        assert_eq!(v[0], p(1, Some(0), Some(9)));
        assert_eq!(v[2].height, 2);
    }
}
