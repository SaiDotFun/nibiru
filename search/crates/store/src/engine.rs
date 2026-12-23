//! The ordered key-value operations the store needs, on fjall.

use std::path::Path;

use fjall::Readable as _;
use nibiru_search_types::{Error, Result};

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

/// Used only when a table is created. fjall stores the options and reads them
/// back on every open, so an existing index keeps its old ones until it is
/// deleted and filled again.
fn fjall_options(table: Table) -> fjall::KeyspaceCreateOptions {
    use fjall::config::{BlockSizePolicy, FilterPolicy, PinningPolicy};
    // Every table has its own write buffer, and full ones wait in memory until
    // they are on disk. With the default of 64 MiB a first fill peaked at 417 MiB,
    // with 16 MiB at 270 MiB, and it was no slower.
    let options = fjall::KeyspaceCreateOptions::default().max_memtable_size(16 << 20);
    // Files that arrive in height order move down the levels without being
    // rewritten, and would keep the filter and index of their first level in
    // memory until a restart: about 2.4 bytes for each block and transaction.
    let unpinned = |options: fjall::KeyspaceCreateOptions| {
        options
            .filter_block_pinning_policy(PinningPolicy::all(false))
            .index_block_pinning_policy(PinningPolicy::all(false))
    };
    match table {
        // Neighboring records share most of their text. With lz4 on 64 KiB,
        // real records take a third of the space they do on 4 KiB.
        Table::Block | Table::Tx => {
            unpinned(options).data_block_size_policy(BlockSizePolicy::all(64 * 1024))
        }
        // Only range reads, which cannot use a filter.
        Table::Posting => unpinned(options).filter_policy(FilterPolicy::disabled()),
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
        let entries = range.map(|item| {
            let (k, v) = item.into_inner().map_err(storage)?;
            Ok((k.to_vec(), v.to_vec()))
        });
        Ok(if reverse { Box::new(entries.rev()) } else { Box::new(entries) })
    }
}

#[cfg(test)]
mod tests {
    /// If this fails after an update of fjall, new options may reach existing
    /// indexes, and the comments that say otherwise are out of date.
    #[test]
    fn an_existing_table_keeps_its_first_options() {
        let write = |table: &fjall::Keyspace| {
            // About 6 MiB of random bytes, which fills several 1 MiB buffers.
            let mut random = 1u64;
            for i in 0..6000u32 {
                let value = std::array::from_fn::<u8, 1024, _>(|_| {
                    random = random.wrapping_mul(6364136223846793005).wrapping_add(1);
                    (random >> 56) as u8
                });
                table.insert(i.to_be_bytes(), value).unwrap();
            }
            std::thread::sleep(std::time::Duration::from_secs(1));
            table.table_count()
        };
        let with = |mib: u64| {
            move || fjall::KeyspaceCreateOptions::default().max_memtable_size(mib << 20)
        };
        let dir = tempfile::tempdir().unwrap();
        for first in [1, 64] {
            let path = dir.path().join(first.to_string());
            let open = || fjall::Database::builder(&path).open().unwrap();
            open().keyspace("t", with(first)).unwrap();
            // Opened again with the other size.
            let db = open();
            let files = write(&db.keyspace("t", with(65 - first)).unwrap());
            assert_eq!(files > 0, first == 1, "created with {first} MiB: {files} files");
        }
    }
}
