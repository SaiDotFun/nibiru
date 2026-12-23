//! Counts the keys that searches read, to compare the cost of queries.

use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

use nibiru_search_store::{Engine, Entry, EntryIter, Snapshot, Table};
use nibiru_search_types::Result;

pub struct Counted<E> {
    pub engine: E,
    pub reads: Arc<AtomicU64>,
}

pub struct CountedSnapshot<S> {
    snapshot: S,
    reads: Arc<AtomicU64>,
}

impl<E: Engine> Engine for Counted<E> {
    type Snapshot = CountedSnapshot<E::Snapshot>;

    fn snapshot(&self) -> Result<Self::Snapshot> {
        Ok(CountedSnapshot {
            snapshot: self.engine.snapshot()?,
            reads: self.reads.clone(),
        })
    }

    fn commit(&self, entries: Vec<Entry>) -> Result<()> {
        self.engine.commit(entries)
    }

    fn table_bytes(&self, table: Table) -> Result<u64> {
        self.engine.table_bytes(table)
    }
}

impl<S: Snapshot> Snapshot for CountedSnapshot<S> {
    fn get(&self, table: Table, key: &[u8]) -> Result<Option<Vec<u8>>> {
        self.reads.fetch_add(1, Ordering::Relaxed);
        self.snapshot.get(table, key)
    }

    fn range(
        &self,
        table: Table,
        first: &[u8],
        last: &[u8],
        reverse: bool,
    ) -> Result<EntryIter> {
        let reads = self.reads.clone();
        let entries = self.snapshot.range(table, first, last, reverse)?;
        Ok(Box::new(entries.inspect(move |_| {
            reads.fetch_add(1, Ordering::Relaxed);
        })))
    }
}
