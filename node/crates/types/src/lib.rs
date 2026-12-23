//! Interfaces shared by the Rust node crates. Crates depend on this one and
//! not on each other's internals, so each can be built and tested alone.

use std::collections::BTreeMap;
use std::ops::Bound;

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("store: {0}")]
    Store(String),
    #[error("height {0} is outside retained history")]
    Pruned(u64),
    #[error("out of gas: used {used}, limit {limit}")]
    OutOfGas { used: u64, limit: u64 },
    #[error("unauthorized: {0}")]
    Unauthorized(String),
    #[error("invalid: {0}")]
    Invalid(String),
    #[error("unsupported: {0}")]
    Unsupported(String),
}
pub type Result<T> = std::result::Result<T, Error>;

pub type Record = (Vec<u8>, Vec<u8>);
pub type RecordIter<'a> = Box<dyn Iterator<Item = Result<Record>> + 'a>;

/// Reads one flat key space. Bounds are `[start, end)`; `None` is unbounded.
pub trait KvRead {
    fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>>;
    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'a>>;
}

pub trait KvWrite: KvRead {
    fn set(&mut self, key: &[u8], value: &[u8]) -> Result<()>;
    fn delete(&mut self, key: &[u8]) -> Result<()>;
}

/// A block's net writes: `None` deletes the key.
pub type Batch = BTreeMap<Vec<u8>, Option<Vec<u8>>>;

/// Durable state. `commit` persists one block atomically and returns the
/// app hash; a failed commit leaves the previous height intact.
pub trait StateStore: Send + Sync {
    type View: KvRead;
    fn height(&self) -> u64;
    fn app_hash(&self) -> [u8; 32];
    fn latest(&self) -> Result<Self::View>;
    fn at(&self, height: u64) -> Result<Self::View>;
    /// The app hash that `commit` would return for the same arguments. Writes
    /// nothing. Consensus needs it from `FinalizeBlock`, before `Commit`.
    fn next_app_hash(&self, height: u64, batch: &Batch) -> Result<[u8; 32]>;
    fn commit(&self, height: u64, batch: Batch) -> Result<[u8; 32]>;
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Event {
    pub kind: String,
    pub attributes: Vec<(String, String)>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct BlockCtx {
    pub chain_id: String,
    pub height: u64,
    pub time_unix_nanos: i64,
    pub proposer: Vec<u8>,
    /// `last_commit_hash` of the block's header. Go's EVM derives prevrandao
    /// from it. Empty where Go has no header.
    pub last_commit_hash: Vec<u8>,
}

/// A decoded message: protobuf type URL and its encoded body.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct AnyMsg {
    pub type_url: String,
    pub value: Vec<u8>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ExecResult {
    pub data: Vec<u8>,
    pub events: Vec<Event>,
    pub gas_used: u64,
}

pub trait GasMeter {
    fn consume(&mut self, amount: u64) -> Result<()>;
    fn used(&self) -> u64;
    fn limit(&self) -> u64;
}

/// One module, native or contract-backed. The router owns branching: a
/// returned error means the caller discards every write made in the call.
pub trait Module: Send + Sync {
    fn name(&self) -> &str;
    fn execute(
        &self,
        ctx: &BlockCtx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        sender: &str,
        msg: &AnyMsg,
    ) -> Result<ExecResult>;
    fn query(
        &self,
        ctx: &BlockCtx,
        store: &dyn KvRead,
        path: &str,
        data: &[u8],
    ) -> Result<Vec<u8>>;
    fn begin_block(
        &self,
        _: &BlockCtx,
        _: &mut dyn KvWrite,
    ) -> Result<Vec<Event>> {
        Ok(vec![])
    }
    fn end_block(
        &self,
        _: &BlockCtx,
        _: &mut dyn KvWrite,
    ) -> Result<Vec<Event>> {
        Ok(vec![])
    }
}

/// In-memory store for tests in every crate.
#[derive(Clone, Debug, Default)]
pub struct MemStore(pub BTreeMap<Vec<u8>, Vec<u8>>);

impl KvRead for MemStore {
    fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>> {
        Ok(self.0.get(key).cloned())
    }
    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'a>> {
        if let (Some(s), Some(e)) = (start, end) {
            if s >= e {
                return Ok(Box::new(std::iter::empty()));
            }
        }
        let lo = start.map_or(Bound::Unbounded, |s| Bound::Included(s.to_vec()));
        let hi = end.map_or(Bound::Unbounded, |e| Bound::Excluded(e.to_vec()));
        let it = self
            .0
            .range((lo, hi))
            .map(|(k, v)| Ok((k.clone(), v.clone())));
        Ok(if reverse {
            Box::new(it.rev())
        } else {
            Box::new(it)
        })
    }
}

impl KvWrite for MemStore {
    fn set(&mut self, key: &[u8], value: &[u8]) -> Result<()> {
        self.0.insert(key.to_vec(), value.to_vec());
        Ok(())
    }
    fn delete(&mut self, key: &[u8]) -> Result<()> {
        self.0.remove(key);
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn mem_store_ranges_are_half_open_and_reversible() {
        let mut s = MemStore::default();
        for k in [b"a", b"b", b"c"] {
            s.set(k, k).unwrap();
        }
        let keys = |rev| -> Vec<Vec<u8>> {
            s.range(Some(b"a"), Some(b"c"), rev)
                .unwrap()
                .map(|r| r.unwrap().0)
                .collect()
        };
        assert_eq!(keys(false), vec![b"a".to_vec(), b"b".to_vec()]);
        assert_eq!(keys(true), vec![b"b".to_vec(), b"a".to_vec()]);
        assert_eq!(s.range(Some(b"c"), Some(b"a"), false).unwrap().count(), 0);
    }
}
