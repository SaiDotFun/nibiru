//! The EVM index on disk and its queries.

use std::path::Path;

use nibiru_search_codec::{gaps, require, Coverage, Link};
use nibiru_search_types::{BlockRecord, Error, Result};
use prost::Message;
use redb::{
    Database, ReadTransaction, ReadableDatabase, ReadableTable, TableDefinition,
};

use crate::block::{EvmBlock, Log, Receipt};
use crate::bloom::Bloom;
use crate::tx::{Address, Hash};

/// Place in the chain: height, then position in the block.
type At = (u64, u32);

const META: TableDefinition<&str, &[u8]> = TableDefinition::new("meta");
/// Height to block hash, followed by the bloom filter unless it is zero.
const BLOCKS: TableDefinition<u64, &[u8]> = TableDefinition::new("blocks");
const HEIGHTS: TableDefinition<Hash, u64> = TableDefinition::new("heights");
const RECEIPTS: TableDefinition<At, &[u8]> = TableDefinition::new("receipts");
const TX_HASHES: TableDefinition<Hash, At> = TableDefinition::new("tx_hashes");
const LOGS: TableDefinition<At, &[u8]> = TableDefinition::new("logs");
/// [`term`] and big-endian [`At`] of every log.
const TERMS: TableDefinition<&[u8], ()> = TableDefinition::new("terms");

const COVERAGE: &str = "coverage";

fn db<E: Into<redb::Error>>(e: E) -> Error {
    Error::Storage(e.into().to_string())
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
            && self.topics.iter().zip(&log.topics).all(|(any, t)| any.is_empty() || any.contains(t))
    }

    /// Go looks inside a block only if its recorded bloom filter passes. That
    /// hides logs of messages that are not Ethereum transactions, because the
    /// chain leaves them out of the filter.
    fn may_match(&self, bloom: &Bloom) -> bool {
        (self.addresses.is_empty() || self.addresses.iter().any(|a| bloom.may_contain(a)))
            && self
                .topics
                .iter()
                .all(|any| any.is_empty() || any.iter().any(|t| bloom.may_contain(t)))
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
        Self { logs: 10_000, blocks: 10_000 }
    }
}

pub struct EvmIndex {
    db: Database,
    start: u64,
}

impl EvmIndex {
    /// Opens or creates the index. `start` is the first height it is meant to
    /// hold. Until every height from there on is indexed, a hash that is not
    /// found gives `NotCovered` instead of `None`.
    pub fn open(path: impl AsRef<Path>, start: u64) -> Result<Self> {
        Self::with(Database::create(path).map_err(db)?, start)
    }

    fn with(database: Database, start: u64) -> Result<Self> {
        let index = Self { db: database, start };
        let w = index.db.begin_write().map_err(db)?;
        w.open_table(META).map_err(db)?;
        w.open_table(BLOCKS).map_err(db)?;
        w.open_table(HEIGHTS).map_err(db)?;
        w.open_table(RECEIPTS).map_err(db)?;
        w.open_table(TX_HASHES).map_err(db)?;
        w.open_table(LOGS).map_err(db)?;
        w.open_table(TERMS).map_err(db)?;
        w.commit().map_err(db)?;
        Ok(index)
    }

    /// Commits the blocks and the coverage together. Blocks may arrive in any
    /// order, and one that is already indexed is skipped.
    pub fn append(&self, blocks: &[BlockRecord]) -> Result<()> {
        let w = self.db.begin_write().map_err(db)?;
        {
            let mut meta = w.open_table(META).map_err(db)?;
            let mut block_table = w.open_table(BLOCKS).map_err(db)?;
            let mut heights = w.open_table(HEIGHTS).map_err(db)?;
            let mut receipts = w.open_table(RECEIPTS).map_err(db)?;
            let mut tx_hashes = w.open_table(TX_HASHES).map_err(db)?;
            let mut logs = w.open_table(LOGS).map_err(db)?;
            let mut terms = w.open_table(TERMS).map_err(db)?;

            let mut coverage = read_coverage(&meta)?;
            for block in blocks {
                let new = coverage.insert(Link::from(block), |height| {
                    let row = block_table.get(height).map_err(db)?;
                    Ok(split_block(row.ok_or_else(corrupt)?.value())?.0)
                })?;
                if !new {
                    continue;
                }
                let height = block.height;
                let evm = EvmBlock::derive(block)?;

                let mut row = block.hash.to_vec();
                if !evm.bloom.is_zero() {
                    row.extend(evm.bloom.0);
                }
                block_table.insert(height, row.as_slice()).map_err(db)?;
                heights.insert(block.hash, height).map_err(db)?;

                for (i, log) in evm.logs.iter().enumerate() {
                    let at = (height, i as u32);
                    let row = LogRow::new(log, height, &block.hash).encode_to_vec();
                    logs.insert(at, row.as_slice()).map_err(db)?;
                    terms.insert(key(&term(0, &log.address), at).as_slice(), ()).map_err(db)?;
                    for (n, topic) in (1..).zip(&log.topics) {
                        terms.insert(key(&term(n, topic), at).as_slice(), ()).map_err(db)?;
                    }
                }
                for r in &evm.receipts {
                    let at = (height, r.index);
                    receipts.insert(at, ReceiptRow::new(r).encode_to_vec().as_slice()).map_err(db)?;
                    // A hash can appear twice; Go keeps the highest one.
                    let known = tx_hashes.get(r.tx_hash).map_err(db)?.map(|v| v.value());
                    if known.is_none_or(|k| k < at) {
                        tx_hashes.insert(r.tx_hash, at).map_err(db)?;
                    }
                }
            }
            meta.insert(COVERAGE, coverage.encode().as_slice()).map_err(db)?;
        }
        w.commit().map_err(db)
    }

    /// Indexes up to `max` blocks that another store already holds, newest
    /// first, and returns how many. `covered` is that store's coverage and
    /// `load` reads one of its blocks. Zero means there is nothing left, so a
    /// service calls this until then and again when new blocks arrive. A new or
    /// deleted index fills this way without asking a node.
    pub fn catch_up(
        &self,
        covered: &[(u64, u64)],
        max: u64,
        load: impl Fn(u64) -> Result<BlockRecord>,
    ) -> Result<u64> {
        let own = self.coverage()?;
        let missing = covered
            .iter()
            .rev()
            .find_map(|&(from, to)| gaps(&own, from.max(self.start), to).next_back());
        let Some((from, to)) = missing else { return Ok(0) };
        let from = from.max((to + 1).saturating_sub(max.max(1)));
        self.append(&(from..=to).map(load).collect::<Result<Vec<_>>>()?)?;
        Ok(to - from + 1)
    }

    /// Inclusive ranges of indexed heights, ascending.
    pub fn coverage(&self) -> Result<Vec<(u64, u64)>> {
        self.read()?.coverage()
    }

    /// The receipt of an Ethereum transaction hash.
    pub fn receipt(&self, hash: &Hash) -> Result<Option<(Receipt, Vec<Log>)>> {
        let r = self.read()?;
        let table = r.0.open_table(TX_HASHES).map_err(db)?;
        let at = table.get(*hash).map_err(db)?.map(|v| v.value());
        match at {
            Some(at) => Ok(r.receipts(at.0, at.1, at.1)?.pop()),
            None => self.absent(&r),
        }
    }

    /// Receipts of a block in transaction order. `None` means there is no
    /// block with that hash.
    pub fn block_receipts(&self, id: BlockId) -> Result<Option<Vec<(Receipt, Vec<Log>)>>> {
        let r = self.read()?;
        let height = match id {
            BlockId::Latest => self.head(&r)?,
            BlockId::Number(n) => n.max(1),
            BlockId::Hash(h) => match r.height(&h)? {
                Some(height) => height,
                None => return self.absent(&r),
            },
        };
        require(&r.coverage()?, height, height)?;
        r.receipts(height, 0, u32::MAX).map(Some)
    }

    /// Logs of one block. Fails if no block has that hash. `check` stops the
    /// search with the error it returns.
    pub fn block_logs(
        &self,
        hash: &Hash,
        filter: &Filter,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Vec<Log>> {
        let r = self.read()?;
        let height = match r.height(hash)? {
            Some(height) => height,
            None => {
                self.absent::<()>(&r)?;
                return Err(Error::Query(format!("block 0x{} not found", hex::encode(hash))));
            }
        };
        // Go applies no limit here: the block is one that fit in consensus.
        r.logs(filter, height, height, usize::MAX, check)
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
        let r = self.read()?;
        let head = self.head(&r)?;
        let from = from.unwrap_or(head).max(1);
        let to = to.unwrap_or(head).max(1);
        if to.saturating_sub(from) > limits.blocks {
            let max = limits.blocks;
            return Err(Error::Query(format!("maximum [from, to] blocks distance: {max}")));
        }
        if from > to {
            return Ok(vec![]);
        }
        require(&r.coverage()?, from, to)?;
        r.logs(filter, from, to, limits.logs, check)
    }

    fn read(&self) -> Result<Reader> {
        Ok(Reader(self.db.begin_read().map_err(db)?))
    }

    fn head(&self, r: &Reader) -> Result<u64> {
        let nothing = Error::NotCovered { from: self.start, to: self.start };
        r.coverage()?.last().map(|c| c.1).ok_or(nothing)
    }

    /// The answer for a hash that is not in the index.
    fn absent<T>(&self, r: &Reader) -> Result<Option<T>> {
        let head = self.head(r)?;
        match gaps(&r.coverage()?, self.start, head).next() {
            Some((from, to)) => Err(Error::NotCovered { from, to }),
            None => Ok(None),
        }
    }
}

/// One consistent view of the index.
struct Reader(ReadTransaction);

impl Reader {
    fn coverage(&self) -> Result<Vec<(u64, u64)>> {
        Ok(read_coverage(&self.0.open_table(META).map_err(db)?)?.heights())
    }

    fn height(&self, hash: &Hash) -> Result<Option<u64>> {
        let table = self.0.open_table(HEIGHTS).map_err(db)?;
        let row = table.get(*hash).map_err(db)?;
        Ok(row.map(|v| v.value()))
    }

    fn block(&self, height: u64) -> Result<(Hash, Bloom)> {
        let table = self.0.open_table(BLOCKS).map_err(db)?;
        let row = table.get(height).map_err(db)?.ok_or_else(corrupt)?;
        split_block(row.value())
    }

    /// Receipts `first..=last` of a block, with their logs.
    fn receipts(
        &self,
        height: u64,
        first: u32,
        last: u32,
    ) -> Result<Vec<(Receipt, Vec<Log>)>> {
        let block_hash = self.block(height)?.0;
        let table = self.0.open_table(RECEIPTS).map_err(db)?;
        let logs = self.0.open_table(LOGS).map_err(db)?;
        let mut out = Vec::new();
        for row in table.range((height, first)..=(height, last)).map_err(db)? {
            let (at, value) = row.map_err(db)?;
            let row = ReceiptRow::decode(value.value()).map_err(|_| corrupt())?;
            let end = row.first_log.checked_add(row.log_count).ok_or_else(corrupt)?;
            let mut own = Vec::new();
            for log in logs.range((height, row.first_log)..(height, end)).map_err(db)? {
                own.push(read_log(log.map_err(db)?.1.value(), height, &block_hash)?);
            }
            out.push((row.receipt(height, at.value().1, block_hash)?, own));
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
    ) -> Result<Vec<Log>> {
        let logs = self.0.open_table(LOGS).map_err(db)?;
        let terms = self.0.open_table(TERMS).map_err(db)?;
        let mut clauses: Vec<Vec<Cursor>> = Vec::new();
        if !filter.addresses.is_empty() {
            clauses.push(filter.addresses.iter().map(|a| Cursor::new(term(0, a))).collect());
        }
        for (n, any) in (1..).zip(&filter.topics).filter(|(_, any)| !any.is_empty()) {
            clauses.push(any.iter().map(|t| Cursor::new(term(n, t))).collect());
        }

        let mut out = Vec::new();
        let mut block: Option<(u64, Hash, bool)> = None;
        let mut at = (from, 0);
        loop {
            check()?;
            // Without terms every log is a candidate.
            if clauses.is_empty() {
                match logs.range(at..=(to, u32::MAX)).map_err(db)?.next() {
                    Some(row) => at = row.map_err(db)?.0.value(),
                    None => return Ok(out),
                }
            }
            // Move `at` forward until every clause has a log exactly there.
            let mut moved = true;
            while moved {
                check()?;
                moved = false;
                for clause in &mut clauses {
                    let mut next = None;
                    for cursor in clause.iter_mut() {
                        let found = cursor.seek(&terms, at, to)?;
                        next = [next, found].into_iter().flatten().min();
                    }
                    let Some(next) = next else { return Ok(out) };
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
                    return Ok(out);
                }
                at = (at.0 + 1, 0);
                continue;
            }
            let row = logs.get(at).map_err(db)?.ok_or_else(corrupt)?;
            let log = read_log(row.value(), at.0, &hash)?;
            if filter.matches(&log) {
                if out.len() == max {
                    return Err(Error::Query(format!("query returned more than {max} results")));
                }
                out.push(log);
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
        Self { term, next: Some((0, 0)) }
    }

    /// Moves to the first log at or after `at`. `None` means there is none up
    /// to height `to`.
    fn seek(
        &mut self,
        terms: &impl ReadableTable<&'static [u8], ()>,
        at: At,
        to: u64,
    ) -> Result<Option<At>> {
        if self.next.is_some_and(|n| n < at) {
            let (lo, hi) = (key(&self.term, at), key(&self.term, (to, u32::MAX)));
            let row = terms.range(lo.as_slice()..=hi.as_slice()).map_err(db)?.next();
            self.next = match row {
                Some(row) => Some(split_key(row.map_err(db)?.0.value())?),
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

fn read_coverage(meta: &impl ReadableTable<&'static str, &'static [u8]>) -> Result<Coverage> {
    match meta.get(COVERAGE).map_err(db)? {
        Some(row) => Ok(Coverage::decode(row.value())?),
        None => Ok(Coverage::default()),
    }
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
            block_hash: (l.block_hash != *block_hash).then(|| l.block_hash.to_vec()),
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

    fn receipt(&self, height: u64, index: u32, block_hash: Hash) -> Result<Receipt> {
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
