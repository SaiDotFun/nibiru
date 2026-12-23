//! The ordered key-value operations the store needs, on redb and on fjall.

use std::path::Path;

use fjall::Readable as _;
use nibiru_search_types::{Error, Result};
use redb::{ReadableDatabase as _, ReadableTable as _, ReadableTableMetadata as _, TableDefinition};

/// One ordered key space per kind of entry.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum Table {
    Meta,
    Field,
    Block,
    TxCount,
    Tx,
    Hash,
    Superseded,
    Posting,
    Run,
}

impl Table {
    pub const ALL: [Table; 9] = [
        Table::Meta,
        Table::Field,
        Table::Block,
        Table::TxCount,
        Table::Tx,
        Table::Hash,
        Table::Superseded,
        Table::Posting,
        Table::Run,
    ];

    pub fn name(self) -> &'static str {
        match self {
            Table::Meta => "meta",
            Table::Field => "field",
            Table::Block => "block",
            Table::TxCount => "tx_count",
            Table::Tx => "tx",
            Table::Hash => "hash",
            Table::Superseded => "superseded",
            Table::Posting => "posting",
            Table::Run => "run",
        }
    }
}

pub struct Entry {
    pub table: Table,
    pub key: Vec<u8>,
    /// `None` deletes the key.
    pub value: Option<Vec<u8>>,
}

impl Entry {
    pub fn put(table: Table, key: impl Into<Vec<u8>>, value: impl Into<Vec<u8>>) -> Self {
        Self { table, key: key.into(), value: Some(value.into()) }
    }

    pub fn delete(table: Table, key: impl Into<Vec<u8>>) -> Self {
        Self { table, key: key.into(), value: None }
    }
}

pub type EntryIter = Box<dyn Iterator<Item = Result<(Vec<u8>, Vec<u8>)>>>;

pub trait Engine: Send + Sync {
    type Snapshot: Snapshot;

    fn snapshot(&self) -> Result<Self::Snapshot>;
    /// Writes every entry or none, and returns once they are on disk.
    fn commit(&self, entries: Vec<Entry>) -> Result<()>;
    /// Bytes on disk, without data that is still in memory or in a journal.
    fn table_bytes(&self, table: Table) -> Result<u64>;
}

/// A consistent view that later commits do not change.
pub trait Snapshot {
    fn get(&self, table: Table, key: &[u8]) -> Result<Option<Vec<u8>>>;
    /// Entries with `first <= key <= last`. The iterator owns its view.
    fn range(&self, table: Table, first: &[u8], last: &[u8], reverse: bool) -> Result<EntryIter>;
}

pub(crate) fn storage(e: impl std::fmt::Display) -> Error {
    Error::Storage(e.to_string())
}

fn directed<T: 'static>(
    iter: impl DoubleEndedIterator<Item = T> + 'static,
    reverse: bool,
) -> Box<dyn Iterator<Item = T>> {
    if reverse {
        Box::new(iter.rev())
    } else {
        Box::new(iter)
    }
}

fn redb_table(table: Table) -> TableDefinition<'static, &'static [u8], &'static [u8]> {
    TableDefinition::new(table.name())
}

pub struct Redb(redb::Database);

impl Redb {
    pub fn open(path: &Path, cache_bytes: usize) -> Result<Self> {
        let db = redb::Database::builder()
            .set_cache_size(cache_bytes)
            .create(path)
            .map_err(storage)?;
        let tx = db.begin_write().map_err(storage)?;
        for table in Table::ALL {
            tx.open_table(redb_table(table)).map_err(storage)?;
        }
        tx.commit().map_err(storage)?;
        Ok(Self(db))
    }

    /// Shrinks the file. No reader or writer may be active.
    pub fn compact(&mut self) -> Result<()> {
        self.0.compact(redb::CompactionMode::Maximum).map_err(storage)?;
        Ok(())
    }
}

impl Engine for Redb {
    type Snapshot = redb::ReadTransaction;

    fn snapshot(&self) -> Result<Self::Snapshot> {
        self.0.begin_read().map_err(storage)
    }

    fn commit(&self, entries: Vec<Entry>) -> Result<()> {
        let tx = self.0.begin_write().map_err(storage)?;
        for group in entries.chunk_by(|a, b| a.table == b.table) {
            let mut table = tx.open_table(redb_table(group[0].table)).map_err(storage)?;
            for e in group {
                match &e.value {
                    Some(value) => table.insert(e.key.as_slice(), value.as_slice()),
                    None => table.remove(e.key.as_slice()),
                }
                .map_err(storage)?;
            }
        }
        tx.commit().map_err(storage)
    }

    fn table_bytes(&self, table: Table) -> Result<u64> {
        let table = self.snapshot()?.open_table(redb_table(table)).map_err(storage)?;
        let stats = table.stats().map_err(storage)?;
        Ok(stats.stored_bytes() + stats.metadata_bytes() + stats.fragmented_bytes())
    }
}

impl Snapshot for redb::ReadTransaction {
    fn get(&self, table: Table, key: &[u8]) -> Result<Option<Vec<u8>>> {
        let table = self.open_table(redb_table(table)).map_err(storage)?;
        let value = table.get(key).map_err(storage)?;
        Ok(value.map(|v| v.value().to_vec()))
    }

    fn range(&self, table: Table, first: &[u8], last: &[u8], reverse: bool) -> Result<EntryIter> {
        let table = self.open_table(redb_table(table)).map_err(storage)?;
        let range = table.range_owned(first..=last).map_err(storage)?;
        Ok(directed(
            range.map(|item| {
                let (k, v) = item.map_err(storage)?;
                Ok((k.value().to_vec(), v.value().to_vec()))
            }),
            reverse,
        ))
    }
}

fn fjall_options(table: Table) -> fjall::KeyspaceCreateOptions {
    use fjall::config::{BlockSizePolicy, FilterPolicy};
    let options = fjall::KeyspaceCreateOptions::default();
    match table {
        // Neighboring records share most of their text. With lz4 on 64 KiB,
        // real records take a third of the space they do on 4 KiB.
        Table::Block | Table::Tx => {
            options.data_block_size_policy(BlockSizePolicy::all(64 * 1024))
        }
        // Only range reads, which cannot use a filter.
        Table::Posting => options.filter_policy(FilterPolicy::disabled()),
        _ => options,
    }
}

pub struct Fjall {
    db: fjall::Database,
    tables: Vec<fjall::Keyspace>,
}

impl Fjall {
    pub fn open(path: &Path, cache_bytes: u64) -> Result<Self> {
        let db = fjall::Database::builder(path)
            .cache_size(cache_bytes)
            .open()
            .map_err(storage)?;
        let tables = Table::ALL
            .iter()
            .map(|t| db.keyspace(t.name(), || fjall_options(*t)).map_err(storage))
            .collect::<Result<_>>()?;
        Ok(Self { db, tables })
    }

    /// Flushes and merges every table into its smallest form.
    pub fn compact(&mut self) -> Result<()> {
        for table in &self.tables {
            table.rotate_memtable_and_wait().map_err(storage)?;
            table.major_compact().map_err(storage)?;
        }
        Ok(())
    }
}

pub struct FjallSnapshot {
    view: fjall::Snapshot,
    tables: Vec<fjall::Keyspace>,
}

impl Engine for Fjall {
    type Snapshot = FjallSnapshot;

    fn snapshot(&self) -> Result<Self::Snapshot> {
        Ok(FjallSnapshot { view: self.db.snapshot(), tables: self.tables.clone() })
    }

    fn commit(&self, entries: Vec<Entry>) -> Result<()> {
        let mut batch = self.db.batch().durability(Some(fjall::PersistMode::SyncAll));
        for e in entries {
            let table = &self.tables[e.table as usize];
            match e.value {
                Some(value) => batch.insert(table, e.key, value),
                None => batch.remove(table, e.key),
            }
        }
        batch.commit().map_err(storage)
    }

    fn table_bytes(&self, table: Table) -> Result<u64> {
        Ok(self.tables[table as usize].disk_space())
    }
}

impl Snapshot for FjallSnapshot {
    fn get(&self, table: Table, key: &[u8]) -> Result<Option<Vec<u8>>> {
        let value = self.view.get(&self.tables[table as usize], key).map_err(storage)?;
        Ok(value.map(|v| v.to_vec()))
    }

    fn range(&self, table: Table, first: &[u8], last: &[u8], reverse: bool) -> Result<EntryIter> {
        let range = self.view.range(&self.tables[table as usize], first..=last);
        Ok(directed(
            range.map(|item| {
                let (k, v) = item.into_inner().map_err(storage)?;
                Ok((k.to_vec(), v.to_vec()))
            }),
            reverse,
        ))
    }
}
