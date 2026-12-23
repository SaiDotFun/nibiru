//! The EVM index on disk and its queries.

use std::collections::{BTreeMap, HashMap};
use std::fmt::Display;
use std::path::Path;
use std::sync::{Mutex, MutexGuard, PoisonError};

use fjall::config::PinningPolicy;
use fjall::{
    Database, Keyspace, KeyspaceCreateOptions, PersistMode, Readable, Snapshot,
};
use nibiru_search_codec::{gaps, require, Coverage, Link};
use nibiru_search_types::{BlockRecord, Error, Result};
use prost::Message;

use crate::block::{receipt_hashes, EvmBlock, Log, Receipt};
use crate::bloom::Bloom;
use crate::tx::{Address, Hash};

/// Place in the chain: height, then position in the block.
type At = (u64, u32);

const COVERAGE: &str = "coverage";
const CHAIN_ID: &str = "chain_id";
/// Memory for new rows of one table before they go to disk.
const WRITE_BUFFER: u64 = 16 << 20;

fn storage(e: impl Display) -> Error {
    Error::Storage(e.to_string())
}

/// Integers in keys are big-endian, so that byte order is chain order.
struct Tables {
    meta: Keyspace,
    /// Height to block hash, followed by the bloom filter unless it is zero.
    blocks: Keyspace,
    /// Block hash to height.
    heights: Keyspace,
    /// [`At`] to [`ReceiptRow`].
    receipts: Keyspace,
    /// Ethereum transaction hash to [`At`].
    tx_hashes: Keyspace,
    /// [`At`] to [`LogRow`].
    logs: Keyspace,
    /// [`term`] and [`At`] of every log, without a value.
    terms: Keyspace,
}

impl Tables {
    /// Every table, with `meta` at the end.
    fn all(&self) -> [&Keyspace; 7] {
        let Self {
            meta,
            blocks,
            heights,
            receipts,
            tx_hashes,
            logs,
            terms,
        } = self;
        [blocks, heights, receipts, tx_hashes, logs, terms, meta]
    }
}

/// Which logs to return. An empty list matches everything.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Filter {
    pub addresses: Vec<Address>,
    /// Alternatives for each topic position. A log with fewer topics than
    /// this has positions does not match, even if they are wildcards.
    pub topics: Vec<Vec<Hash>>,
}

impl Filter {
    fn matches(&self, log: &Log) -> bool {
        (self.addresses.is_empty() || self.addresses.contains(&log.address))
            && self.topics.len() <= log.topics.len()
            && self
                .topics
                .iter()
                .zip(&log.topics)
                .all(|(any, t)| any.is_empty() || any.contains(t))
    }

    /// Go looks inside a block only if its recorded bloom filter passes. That
    /// hides logs of messages that are not Ethereum transactions, because the
    /// chain leaves them out of the filter.
    fn may_match(&self, bloom: &Bloom) -> bool {
        (self.addresses.is_empty()
            || self.addresses.iter().any(|a| bloom.may_contain(a)))
            && self.topics.iter().all(|any| {
                any.is_empty() || any.iter().any(|t| bloom.may_contain(t))
            })
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum BlockId {
    Hash(Hash),
    Number(u64),
    /// The highest indexed block.
    Latest,
}

#[derive(Clone, Copy, Debug)]
pub struct Limits {
    /// Most logs in one answer.
    pub logs: usize,
    /// Largest difference between the last and first height of a query.
    pub blocks: u64,
}

impl Default for Limits {
    /// The defaults of Go's `logs-cap` and `block-range-cap`.
    fn default() -> Self {
        Self {
            logs: 10_000,
            blocks: 10_000,
        }
    }
}

pub type ReceiptAndLogs = (Receipt, Vec<Log>);

pub struct EvmIndex {
    db: Database,
    tables: Tables,
    /// Held while appending: a batch builds on the rows before it.
    writer: Mutex<()>,
    chain_id: String,
    /// Blocks [`EvmIndex::catch_up`] left out, with the hashes a client could
    /// ask for: that of the block and those of its receipts.
    skipped: Mutex<BTreeMap<u64, Vec<Hash>>>,
    start: u64,
}

impl EvmIndex {
    /// Opens or creates the index of a chain in a directory. An index of another
    /// chain is refused. One that does not name its chain was made by an older
    /// version: it is emptied, and [`EvmIndex::catch_up`] fills it again.
    ///
    /// `start` is the first height the index is meant to hold. Until every height
    /// from there on is indexed, a hash that is not found gives `NotCovered`
    /// instead of `None`.
    pub fn open(
        path: impl AsRef<Path>,
        chain_id: &str,
        start: u64,
    ) -> Result<Self> {
        let db = Database::builder(path).open().map_err(storage)?;
        let options =
            || KeyspaceCreateOptions::default().max_memtable_size(WRITE_BUFFER);
        // Files that arrive in height order would keep the filter and index of
        // their first level in memory until a restart.
        let by_height = || {
            options()
                .filter_block_pinning_policy(PinningPolicy::all(false))
                .index_block_pinning_policy(PinningPolicy::all(false))
        };
        let tables = Tables {
            meta: db.keyspace("meta", options).map_err(storage)?,
            blocks: db.keyspace("blocks", by_height).map_err(storage)?,
            heights: db.keyspace("heights", options).map_err(storage)?,
            receipts: db.keyspace("receipts", by_height).map_err(storage)?,
            tx_hashes: db.keyspace("tx_hashes", options).map_err(storage)?,
            logs: db.keyspace("logs", by_height).map_err(storage)?,
            terms: db.keyspace("terms", options).map_err(storage)?,
        };
        match tables.meta.get(CHAIN_ID).map_err(storage)? {
            Some(id) if &id[..] == chain_id.as_bytes() => {}
            Some(id) => {
                let id = String::from_utf8_lossy(&id);
                return Err(Error::Storage(format!(
                    "the Ethereum index is of chain {id}, not {chain_id}. Delete it, and it is \
                     filled again"
                )));
            }
            None => {
                // Last, so that a stop on the way starts this again.
                for table in tables.all() {
                    table.clear().map_err(storage)?;
                }
                tables.meta.insert(CHAIN_ID, chain_id).map_err(storage)?;
                db.persist(PersistMode::SyncAll).map_err(storage)?;
            }
        }
        let (writer, skipped) = (Mutex::new(()), Mutex::default());
        Ok(Self {
            db,
            tables,
            writer,
            chain_id: chain_id.into(),
            skipped,
            start,
        })
    }

    /// The Cosmos ID of the chain this index belongs to.
    pub fn chain_id(&self) -> &str {
        &self.chain_id
    }

    /// Commits the blocks and the coverage together, and returns once they are
    /// on disk. Blocks may arrive in any order, and one that is already
    /// indexed is skipped.
    pub fn append(&self, blocks: &[BlockRecord]) -> Result<()> {
        let _writer = self.writer.lock().unwrap_or_else(PoisonError::into_inner);
        let old = self.read();
        let t = &self.tables;
        let mut batch = self.db.batch().durability(Some(PersistMode::SyncAll));
        // Rows of this batch, which `old` does not show.
        let mut new_blocks = HashMap::<u64, Hash>::new();
        let mut new_txs = HashMap::<Hash, At>::new();

        let mut coverage = old.coverage()?;
        for block in blocks {
            let height = block.height;
            if block.chain_id != self.chain_id {
                let (id, own) = (&block.chain_id, &self.chain_id);
                return Err(Error::Storage(format!(
                    "block {height} is of chain {id}, not {own}"
                )));
            }
            let new =
                coverage.insert(Link::from(block), |height| match new_blocks
                    .get(&height)
                {
                    Some(hash) => Ok(*hash),
                    None => Ok(old.block(height)?.0),
                })?;
            if !new {
                continue;
            }
            new_blocks.insert(height, block.hash);
            let evm = EvmBlock::derive(block)?;

            let mut row = block.hash.to_vec();
            if !evm.bloom.is_zero() {
                row.extend(evm.bloom.0);
            }
            batch.insert(&t.blocks, height.to_be_bytes(), row);
            batch.insert(&t.heights, block.hash, height.to_be_bytes());

            for (i, log) in evm.logs.iter().enumerate() {
                let at = (height, i as u32);
                let row = LogRow::new(log, height, &block.hash).encode_to_vec();
                batch.insert(&t.logs, key(&[], at), row);
                batch.insert(&t.terms, key(&term(0, &log.address), at), []);
                for (n, topic) in (1..).zip(&log.topics) {
                    batch.insert(&t.terms, key(&term(n, topic), at), []);
                }
            }
            for r in &evm.receipts {
                let at = (height, r.index);
                batch.insert(
                    &t.receipts,
                    key(&[], at),
                    ReceiptRow::new(r).encode_to_vec(),
                );
                // A hash can appear twice; Go keeps the highest one.
                let known = match new_txs.get(&r.tx_hash) {
                    Some(at) => Some(*at),
                    None => old.tx(&r.tx_hash)?,
                };
                if known.is_none_or(|k| k < at) {
                    new_txs.insert(r.tx_hash, at);
                    batch.insert(&t.tx_hashes, r.tx_hash, key(&[], at));
                }
            }
        }
        if new_blocks.is_empty() {
            return Ok(());
        }
        batch.insert(&t.meta, COVERAGE, coverage.encode());
        batch.commit().map_err(storage)
    }

    /// Fails unless every indexed block is also in the store this index is filled
    /// from. `covered` is that store's coverage and `hash` reads the hash of one
    /// of its blocks. Call it before answering: an index left over from another
    /// chain would give that chain's logs. Blocks of a range link to each other,
    /// so the hash of its last block stands for all of them.
    pub fn verify(
        &self,
        covered: &[(u64, u64)],
        hash: impl Fn(u64) -> Result<Option<Hash>>,
    ) -> Result<()> {
        for range in self.read().coverage()?.ranges() {
            let inside = covered
                .iter()
                .any(|(from, to)| *from <= range.from && range.to <= *to);
            if !inside || hash(range.to)? != Some(range.hash) {
                let (from, to) = (range.from, range.to);
                return Err(Error::Storage(format!(
                    "the Ethereum index holds blocks {from} to {to}, which the main index does not \
                     have. Delete the Ethereum index, and it is filled again"
                )));
            }
        }
        Ok(())
    }

    /// Indexes up to `max` blocks that another store already holds, newest
    /// first, and returns how many heights it dealt with. `covered` is that
    /// store's coverage and `load` reads one of its blocks. Zero means there is
    /// nothing left, so a service calls this until then and again when new
    /// blocks arrive. A new or deleted index fills this way without asking a
    /// node.
    ///
    /// A block with events that do not parse is left out until the index is
    /// opened again. It stays out of the coverage, so queries over it fail.
    pub fn catch_up(
        &self,
        covered: &[(u64, u64)],
        max: u64,
        load: impl Fn(u64) -> Result<BlockRecord>,
    ) -> Result<u64> {
        let done = self.dealt_with(self.coverage()?);
        let missing = covered.iter().rev().find_map(|&(from, to)| {
            gaps(&done, from.max(self.start), to).next_back()
        });
        let Some((from, to)) = missing else {
            return Ok(0);
        };
        let from = from.max((to + 1).saturating_sub(max.max(1)));
        let mut blocks = (from..=to).map(load).collect::<Result<Vec<_>>>()?;
        match self.append(&blocks) {
            Err(Error::Source(_)) => {
                blocks.retain(|block| {
                    let good = EvmBlock::derive(block).is_ok();
                    if !good {
                        let mut hashes = receipt_hashes(block);
                        hashes.push(block.hash);
                        self.skipping().insert(block.height, hashes);
                    }
                    good
                });
                self.append(&blocks)?;
            }
            other => other?,
        }
        Ok(to - from + 1)
    }

    /// Heights of the blocks that [`EvmIndex::catch_up`] left out.
    pub fn skipped(&self) -> Vec<u64> {
        self.skipping().keys().copied().collect()
    }

    fn skipping(&self) -> MutexGuard<'_, BTreeMap<u64, Vec<Hash>>> {
        self.skipped.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Adds the skipped heights to covered ranges.
    fn dealt_with(&self, mut covered: Vec<(u64, u64)>) -> Vec<(u64, u64)> {
        covered.extend(self.skipping().keys().map(|height| (*height, *height)));
        covered.sort_unstable();
        covered
    }

    /// Inclusive ranges of indexed heights, ascending.
    pub fn coverage(&self) -> Result<Vec<(u64, u64)>> {
        Ok(self.read().coverage()?.heights())
    }

    /// The receipt of an Ethereum transaction hash.
    pub fn receipt(&self, hash: &Hash) -> Result<Option<ReceiptAndLogs>> {
        let r = self.read();
        match r.tx(hash)? {
            Some(at) => Ok(r.receipts(at.0, at.1, at.1, &|| Ok(()))?.pop()),
            None => self.absent(&r, hash),
        }
    }

    /// Receipts of a block in transaction order. `None` means there is no
    /// block with that hash. `check` stops the search with the error it returns.
    pub fn block_receipts(
        &self,
        id: BlockId,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Option<Vec<ReceiptAndLogs>>> {
        let r = self.read();
        let height = match id {
            BlockId::Latest => self.head(&r)?,
            BlockId::Number(n) => n.max(1),
            BlockId::Hash(h) => match r.height(&h)? {
                Some(height) => height,
                None => return self.absent(&r, &h),
            },
        };
        require(&r.coverage()?.heights(), height, height)?;
        r.receipts(height, 0, u32::MAX, check).map(Some)
    }

    /// Logs of one block. Fails if no block has that hash. `check` stops the
    /// search with the error it returns.
    pub fn block_logs(
        &self,
        hash: &Hash,
        filter: &Filter,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Vec<Log>> {
        let mut logs = Vec::new();
        self.each_block_log(hash, filter, check, &mut |log| logs.push(log))?;
        Ok(logs)
    }

    /// Like [`Self::block_logs`], without holding the logs together. Those
    /// passed on before an error are not a result.
    pub(crate) fn each_block_log(
        &self,
        hash: &Hash,
        filter: &Filter,
        check: &dyn Fn() -> Result<()>,
        found: &mut dyn FnMut(Log),
    ) -> Result<()> {
        let r = self.read();
        let height = match r.height(hash)? {
            Some(height) => height,
            None => {
                self.absent::<()>(&r, hash)?;
                return Err(Error::Query(format!(
                    "block 0x{} not found",
                    hex::encode(hash)
                )));
            }
        };
        // Go applies no limit here: the block is one that fit in consensus.
        r.logs(filter, height, height, usize::MAX, check, found)
    }

    /// Logs from `from` to `to` in chain order. `None` stands for the highest
    /// indexed block. Heights beyond it are not covered, so they fail rather
    /// than hide logs the index has not seen. `check` stops the search with the
    /// error it returns.
    pub fn logs(
        &self,
        filter: &Filter,
        from: Option<u64>,
        to: Option<u64>,
        limits: Limits,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Vec<Log>> {
        let mut logs = Vec::new();
        self.each_log(filter, (from, to), limits, check, &mut |log| {
            logs.push(log)
        })?;
        Ok(logs)
    }

    /// Like [`Self::logs`], without holding the logs together. Those passed on
    /// before an error are not a result.
    pub(crate) fn each_log(
        &self,
        filter: &Filter,
        (from, to): (Option<u64>, Option<u64>),
        limits: Limits,
        check: &dyn Fn() -> Result<()>,
        found: &mut dyn FnMut(Log),
    ) -> Result<()> {
        let r = self.read();
        let head = self.head(&r)?;
        let from = from.unwrap_or(head).max(1);
        let to = to.unwrap_or(head).max(1);
        if to.saturating_sub(from) > limits.blocks {
            let max = limits.blocks;
            return Err(Error::Query(format!(
                "maximum [from, to] blocks distance: {max}"
            )));
        }
        if from > to {
            return Ok(());
        }
        require(&r.coverage()?.heights(), from, to)?;
        r.logs(filter, from, to, limits.logs, check, found)
    }

    fn read(&self) -> Reader<'_> {
        Reader {
            view: self.db.snapshot(),
            tables: &self.tables,
        }
    }

    fn head(&self, r: &Reader) -> Result<u64> {
        let nothing = Error::NotCovered {
            from: self.start,
            to: self.start,
        };
        r.coverage()?.heights().last().map(|c| c.1).ok_or(nothing)
    }

    /// The answer for a hash that is not in the index: an error if a height is
    /// still to be indexed or if the hash belongs to a skipped block.
    fn absent<T>(&self, r: &Reader, hash: &Hash) -> Result<Option<T>> {
        let head = self.head(r)?;
        let done = self.dealt_with(r.coverage()?.heights());
        if let Some((from, to)) = gaps(&done, self.start, head).next() {
            return Err(Error::NotCovered { from, to });
        }
        match self
            .skipping()
            .iter()
            .find(|(_, hashes)| hashes.contains(hash))
        {
            Some((height, _)) => Err(Error::NotCovered {
                from: *height,
                to: *height,
            }),
            None => Ok(None),
        }
    }
}

/// One consistent view of the index.
struct Reader<'a> {
    view: Snapshot,
    tables: &'a Tables,
}

impl Reader<'_> {
    fn get(
        &self,
        table: &Keyspace,
        key: &[u8],
    ) -> Result<Option<fjall::UserValue>> {
        self.view.get(table, key).map_err(storage)
    }

    /// Entries from `first` to `last`, both included. `first` must not be
    /// after `last`.
    fn range(
        &self,
        table: &Keyspace,
        first: Vec<u8>,
        last: Vec<u8>,
    ) -> impl Iterator<Item = Result<(fjall::UserKey, fjall::UserValue)>> {
        self.view
            .range(table, first..=last)
            .map(|row| row.into_inner().map_err(storage))
    }

    fn coverage(&self) -> Result<Coverage> {
        match self.get(&self.tables.meta, COVERAGE.as_bytes())? {
            Some(row) => Ok(Coverage::decode(&row)?),
            None => Ok(Coverage::default()),
        }
    }

    fn height(&self, hash: &Hash) -> Result<Option<u64>> {
        let row = self.get(&self.tables.heights, hash)?;
        row.map(|v| Ok(u64::from_be_bytes(fixed(&v)?))).transpose()
    }

    fn tx(&self, hash: &Hash) -> Result<Option<At>> {
        self.get(&self.tables.tx_hashes, hash)?
            .map(|v| split_key(&v))
            .transpose()
    }

    fn block(&self, height: u64) -> Result<(Hash, Bloom)> {
        let row = self
            .get(&self.tables.blocks, &height.to_be_bytes())?
            .ok_or_else(corrupt)?;
        split_block(&row)
    }

    /// Receipts `first..=last` of a block, with their logs.
    fn receipts(
        &self,
        height: u64,
        first: u32,
        last: u32,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Vec<ReceiptAndLogs>> {
        let block_hash = self.block(height)?.0;
        let mut out = Vec::new();
        let (from, to) = (key(&[], (height, first)), key(&[], (height, last)));
        for row in self.range(&self.tables.receipts, from, to) {
            check()?;
            let (at, row) = row?;
            let row = ReceiptRow::decode(&row[..]).map_err(|_| corrupt())?;
            let mut own = Vec::new();
            if let Some(more) = row.log_count.checked_sub(1) {
                let last =
                    row.first_log.checked_add(more).ok_or_else(corrupt)?;
                let (from, to) = (
                    key(&[], (height, row.first_log)),
                    key(&[], (height, last)),
                );
                for log in self.range(&self.tables.logs, from, to) {
                    own.push(read_log(&log?.1, height, &block_hash)?);
                }
            }
            out.push((row.receipt(height, split_key(&at)?.1, block_hash)?, own));
        }
        Ok(out)
    }

    /// Matching logs in `from..=to`, found by moving one cursor per filter
    /// term forward until all of them stand on the same log. The work follows
    /// the rarest term, and memory follows the answer.
    fn logs(
        &self,
        filter: &Filter,
        from: u64,
        to: u64,
        max: usize,
        check: &dyn Fn() -> Result<()>,
        found: &mut dyn FnMut(Log),
    ) -> Result<()> {
        let mut clauses: Vec<Vec<Cursor>> = Vec::new();
        if !filter.addresses.is_empty() {
            clauses.push(
                filter
                    .addresses
                    .iter()
                    .map(|a| Cursor::new(term(0, a)))
                    .collect(),
            );
        }
        for (n, any) in
            (1..).zip(&filter.topics).filter(|(_, any)| !any.is_empty())
        {
            clauses.push(any.iter().map(|t| Cursor::new(term(n, t))).collect());
        }

        let mut count = 0;
        let mut block: Option<(u64, Hash, bool)> = None;
        let mut at = (from, 0);
        loop {
            check()?;
            // Without terms every log is a candidate.
            if clauses.is_empty() {
                let (first, last) = (key(&[], at), key(&[], (to, u32::MAX)));
                match self.range(&self.tables.logs, first, last).next() {
                    Some(row) => at = split_key(&row?.0)?,
                    None => return Ok(()),
                }
            }
            // Move `at` forward until every clause has a log exactly there.
            let mut moved = true;
            while moved {
                moved = false;
                for clause in &mut clauses {
                    let mut next = None;
                    for cursor in clause.iter_mut() {
                        // A filter can name thousands of addresses.
                        check()?;
                        let found = cursor.seek(self, at, to)?;
                        next = [next, found].into_iter().flatten().min();
                    }
                    let Some(next) = next else { return Ok(()) };
                    moved |= next != at;
                    at = next;
                }
            }

            let (_, hash, open) = match block {
                Some(b) if b.0 == at.0 => b,
                _ => {
                    let (hash, bloom) = self.block(at.0)?;
                    *block.insert((at.0, hash, filter.may_match(&bloom)))
                }
            };
            if !open {
                // Go skips the whole block.
                if at.0 == to {
                    return Ok(());
                }
                at = (at.0 + 1, 0);
                continue;
            }
            let row = self
                .get(&self.tables.logs, &key(&[], at))?
                .ok_or_else(corrupt)?;
            let log = read_log(&row, at.0, &hash)?;
            if filter.matches(&log) {
                if count == max {
                    return Err(Error::Query(format!(
                        "query returned more than {max} results"
                    )));
                }
                count += 1;
                found(log);
            }
            at.1 += 1;
        }
    }
}

/// Position of one term's next log.
struct Cursor {
    term: Vec<u8>,
    next: Option<At>,
}

impl Cursor {
    fn new(term: Vec<u8>) -> Self {
        Self {
            term,
            next: Some((0, 0)),
        }
    }

    /// Moves to the first log at or after `at`. `None` means there is none up
    /// to height `to`.
    fn seek(&mut self, reader: &Reader, at: At, to: u64) -> Result<Option<At>> {
        if self.next.is_some_and(|n| n < at) {
            let (first, last) =
                (key(&self.term, at), key(&self.term, (to, u32::MAX)));
            self.next =
                match reader.range(&reader.tables.terms, first, last).next() {
                    Some(row) => Some(split_key(&row?.0)?),
                    None => None,
                };
        }
        Ok(self.next)
    }
}

/// Index term: which part of the log (0 for the address, else the topic
/// position from 1), then its value. The tag fixes the length, so no term is a
/// prefix of another.
fn term(part: u8, value: &[u8]) -> Vec<u8> {
    [&[part], value].concat()
}

fn key(term: &[u8], at: At) -> Vec<u8> {
    [term, &at.0.to_be_bytes(), &at.1.to_be_bytes()].concat()
}

fn split_key(key: &[u8]) -> Result<At> {
    let (rest, n) = key.split_last_chunk().ok_or_else(corrupt)?;
    let (_, height) = rest.split_last_chunk().ok_or_else(corrupt)?;
    Ok((u64::from_be_bytes(*height), u32::from_be_bytes(*n)))
}

fn corrupt() -> Error {
    Error::Storage("corrupt EVM index".into())
}

fn split_block(row: &[u8]) -> Result<(Hash, Bloom)> {
    let (hash, bloom) = row.split_first_chunk().ok_or_else(corrupt)?;
    let bloom = match bloom {
        [] => Bloom::default(),
        b => Bloom(b.try_into().map_err(|_| corrupt())?),
    };
    Ok((*hash, bloom))
}

fn fixed<const N: usize>(bytes: &[u8]) -> Result<[u8; N]> {
    bytes.try_into().map_err(|_| corrupt())
}

#[derive(Clone, PartialEq, Message)]
struct LogRow {
    #[prost(bytes = "vec", tag = "1")]
    address: Vec<u8>,
    #[prost(bytes = "vec", repeated, tag = "2")]
    topics: Vec<Vec<u8>>,
    #[prost(bytes = "vec", tag = "3")]
    data: Vec<u8>,
    #[prost(bytes = "vec", tag = "4")]
    tx_hash: Vec<u8>,
    #[prost(uint64, tag = "5")]
    tx_index: u64,
    #[prost(uint64, tag = "6")]
    index: u64,
    #[prost(bool, tag = "7")]
    removed: bool,
    // Set only when the event disagrees with the block it is in.
    #[prost(uint64, optional, tag = "8")]
    block_number: Option<u64>,
    #[prost(bytes = "vec", optional, tag = "9")]
    block_hash: Option<Vec<u8>>,
}

impl LogRow {
    fn new(l: &Log, height: u64, block_hash: &Hash) -> Self {
        Self {
            address: l.address.to_vec(),
            topics: l.topics.iter().map(|t| t.to_vec()).collect(),
            data: l.data.clone(),
            tx_hash: l.tx_hash.to_vec(),
            tx_index: l.tx_index,
            index: l.index,
            removed: l.removed,
            block_number: (l.block_number != height).then_some(l.block_number),
            block_hash: (l.block_hash != *block_hash)
                .then(|| l.block_hash.to_vec()),
        }
    }
}

fn read_log(row: &[u8], height: u64, block_hash: &Hash) -> Result<Log> {
    let row = LogRow::decode(row).map_err(|_| corrupt())?;
    Ok(Log {
        address: fixed(&row.address)?,
        topics: row.topics.iter().map(|t| fixed(t)).collect::<Result<_>>()?,
        data: row.data,
        block_number: row.block_number.unwrap_or(height),
        tx_hash: fixed(&row.tx_hash)?,
        tx_index: row.tx_index,
        block_hash: row.block_hash.map_or(Ok(*block_hash), |h| fixed(&h))?,
        index: row.index,
        removed: row.removed,
    })
}

#[derive(Clone, PartialEq, Message)]
struct ReceiptRow {
    #[prost(bytes = "vec", tag = "1")]
    tx_hash: Vec<u8>,
    #[prost(uint32, tag = "2")]
    tx_index: u32,
    #[prost(uint32, tag = "3")]
    msg_index: u32,
    #[prost(uint32, tag = "4")]
    kind: u32,
    #[prost(bool, tag = "5")]
    failed: bool,
    #[prost(uint64, tag = "6")]
    gas_used: u64,
    #[prost(uint64, tag = "7")]
    cumulative_gas_used: u64,
    #[prost(bytes = "vec", optional, tag = "8")]
    from: Option<Vec<u8>>,
    #[prost(bytes = "vec", optional, tag = "9")]
    to: Option<Vec<u8>>,
    #[prost(bytes = "vec", optional, tag = "10")]
    created: Option<Vec<u8>>,
    /// Its logs are a run of the block's logs.
    #[prost(uint32, tag = "11")]
    first_log: u32,
    #[prost(uint32, tag = "12")]
    log_count: u32,
}

impl ReceiptRow {
    fn new(r: &Receipt) -> Self {
        Self {
            tx_hash: r.tx_hash.to_vec(),
            tx_index: r.tx_index,
            msg_index: r.msg_index,
            kind: r.kind.into(),
            failed: r.failed,
            gas_used: r.gas_used,
            cumulative_gas_used: r.cumulative_gas_used,
            from: r.from.map(Vec::from),
            to: r.to.map(Vec::from),
            created: r.created.map(Vec::from),
            first_log: r.first_log,
            log_count: r.log_count,
        }
    }

    fn receipt(
        &self,
        height: u64,
        index: u32,
        block_hash: Hash,
    ) -> Result<Receipt> {
        let address = |a: &Option<Vec<u8>>| a.as_deref().map(fixed).transpose();
        Ok(Receipt {
            tx_hash: fixed(&self.tx_hash)?,
            block_number: height,
            block_hash,
            index,
            tx_index: self.tx_index,
            msg_index: self.msg_index,
            kind: self.kind as u8,
            failed: self.failed,
            gas_used: self.gas_used,
            cumulative_gas_used: self.cumulative_gas_used,
            from: address(&self.from)?,
            to: address(&self.to)?,
            created: address(&self.created)?,
            first_log: self.first_log,
            log_count: self.log_count,
        })
    }
}

#[cfg(test)]
#[path = "index_test.rs"]
mod tests;
