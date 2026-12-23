//! Durable search index: records, transaction hashes, event attributes and
//! coverage, written together.

mod codec;
mod engine;
mod keys;
mod merge;
#[cfg(test)]
mod store_test;

use std::collections::{BTreeMap, HashMap};
use std::path::Path;
use std::sync::Mutex;

use nibiru_search_query::{PositionIter, ScanStore, ValueIter};
use nibiru_search_types::{BlockRecord, Error, Event, Position, Result, SearchStore, TxRecord};

pub use engine::{Engine, Entry, EntryIter, Fjall, Redb, Snapshot, Table};
use engine::storage;
use merge::{merge, Stream};

const VERSION: &[u8] = &[1];
const META_VERSION: &[u8] = b"version";
const META_CHAIN: &[u8] = b"chain_id";
const META_COVERAGE: &[u8] = b"coverage";
const META_FIELDS: &[u8] = b"fields";

/// The event may be found by transaction and block search.
const INDEXED: u8 = 1;
/// Only event search, which ignores the `index` flag, may find it.
const UNINDEXED: u8 = 0;

pub struct Store<E> {
    engine: E,
    /// Held from reading the current state until the commit that depends on it.
    writer: Mutex<()>,
}

impl Store<Redb> {
    pub fn open_redb(path: impl AsRef<Path>, cache_bytes: usize) -> Result<Self> {
        Self::new(Redb::open(path.as_ref(), cache_bytes)?)
    }
}

impl Store<Fjall> {
    pub fn open_fjall(path: impl AsRef<Path>, cache_bytes: u64) -> Result<Self> {
        Self::new(Fjall::open(path.as_ref(), cache_bytes)?)
    }
}

/// How the attributes of an event search condition select index entries.
/// Every form ignores the `index` flag, as Go's event search does.
#[derive(Clone, Copy, Debug)]
pub enum EventKey<'a> {
    /// Events of this type.
    Kind(&'a str),
    /// Events of any type with this attribute key.
    Key(&'a str),
    /// The raw attribute value equals `value`.
    Value { key: &'a str, value: &'a str },
    /// The attribute value is a JSON string that decodes to `value`.
    Json { key: &'a str, value: &'a str },
}

impl<E: Engine> Store<E> {
    pub fn new(engine: E) -> Result<Self> {
        match engine.snapshot()?.get(Table::Meta, META_VERSION)? {
            Some(v) if v == VERSION => {}
            Some(v) => return Err(storage(format!("unsupported index version {v:?}"))),
            None => engine.commit(vec![Entry {
                table: Table::Meta,
                key: META_VERSION.to_vec(),
                value: VERSION.to_vec(),
            }])?,
        }
        Ok(Self { engine, writer: Mutex::new(()) })
    }

    pub fn engine_mut(&mut self) -> &mut E {
        &mut self.engine
    }

    /// The block and its transactions, or `None` if the height is not indexed.
    pub fn block(&self, height: u64) -> Result<Option<BlockRecord>> {
        let snapshot = self.engine.snapshot()?;
        let Some(bytes) = snapshot.get(Table::Block, &height.to_be_bytes())? else {
            return Ok(None);
        };
        let mut block: BlockRecord = codec::decode(&bytes)?;
        let (first, last) = keys::height_bounds(&[], (height, height));
        for item in snapshot.range(Table::Tx, &first, &last, false)? {
            block.txs.push(codec::decode(&item?.1)?);
        }
        Ok(Some(block))
    }

    /// Whether a hash lookup for the transaction at this position returns this
    /// position. It is false for the other inclusions of a repeated hash.
    pub fn is_canonical(&self, height: u64, index: u32) -> Result<bool> {
        let key = keys::tx(height, index);
        Ok(self.engine.snapshot()?.get(Table::Superseded, &key)?.is_none())
    }

    /// Streams the events one condition selects, each once, in chain order.
    pub fn events(
        &self,
        by: EventKey<'_>,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'static>> {
        let snapshot = self.engine.snapshot()?;
        let mut streams = Vec::new();
        match by {
            EventKey::Kind(kind) => {
                if let Some(id) = field_id(&snapshot, "", kind)? {
                    streams.push(scan_field(&snapshot, id, heights, reverse)?);
                }
            }
            EventKey::Key(key) => {
                for id in field_ids_of(&snapshot, key)? {
                    streams.push(scan_field(&snapshot, id, heights, reverse)?);
                }
            }
            EventKey::Value { key, value } => {
                for id in field_ids_of(&snapshot, key)? {
                    let prefix = keys::exact(id, value);
                    streams.push(postings(&snapshot, Table::Exact, prefix, heights, reverse)?);
                }
            }
            EventKey::Json { key, value } => {
                // The usual encoding is found through its raw value.
                let usual = format!("\"{value}\"");
                let usual = (json_string(&usual).as_deref() == Some(value)).then_some(usual);
                for id in field_ids_of(&snapshot, key)? {
                    let prefixes =
                        usual.iter().map(|raw| keys::exact(id, raw)).chain([keys::json(id, value)]);
                    for prefix in prefixes {
                        streams.push(postings(&snapshot, Table::Exact, prefix, heights, reverse)?);
                    }
                }
            }
        }
        let mut last = None;
        Ok(Box::new(merge(streams, reverse).filter_map(move |item| match item {
            Ok((position, _)) => (last.replace(position) != Some(position)).then_some(Ok(position)),
            Err(e) => Some(Err(e)),
        })))
    }
}

impl<E: Engine> SearchStore for Store<E> {
    fn coverage(&self) -> Result<Vec<(u64, u64)>> {
        read_coverage(&self.engine.snapshot()?)
    }

    fn append(&self, blocks: &[BlockRecord]) -> Result<()> {
        // The lock guards no data, so a panic elsewhere leaves nothing broken.
        let _writer = self.writer.lock().unwrap_or_else(|e| e.into_inner());
        let mut batch = Batch::new(self.engine.snapshot()?)?;
        for block in blocks {
            batch.add(block)?;
        }
        match batch.finish()? {
            Some(entries) => self.engine.commit(entries),
            None => Ok(()),
        }
    }

    /// Fails with `NotCovered` if the height is not indexed.
    fn tx(&self, height: u64, index: u32) -> Result<Option<TxRecord>> {
        let snapshot = self.engine.snapshot()?;
        match snapshot.get(Table::Tx, &keys::tx(height, index))? {
            Some(bytes) => codec::decode(&bytes).map(Some),
            None if snapshot.get(Table::Link, &height.to_be_bytes())?.is_some() => Ok(None),
            None => Err(Error::NotCovered { from: height, to: height }),
        }
    }

    /// `None` means the hash is not in any indexed block. Compare `coverage`
    /// with the chain before reporting that the transaction does not exist.
    fn tx_by_hash(&self, hash: &[u8; 32]) -> Result<Option<(u64, TxRecord)>> {
        let snapshot = self.engine.snapshot()?;
        let Some(bytes) = snapshot.get(Table::Hash, hash)? else { return Ok(None) };
        let found = canonical(&decode_inclusions(&bytes)?)
            .ok_or_else(|| storage("transaction hash without an inclusion"))?;
        let bytes = snapshot
            .get(Table::Tx, &keys::tx(found.height, found.index))?
            .ok_or_else(|| storage("transaction hash without its record"))?;
        Ok(Some((found.height, codec::decode(&bytes)?)))
    }

    fn positions<'a>(
        &'a self,
        kind: &str,
        key: &str,
        value: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>> {
        let snapshot = self.engine.snapshot()?;
        let streams = field_ids_joined(&snapshot, kind, key)?
            .into_iter()
            .map(|id| postings(&snapshot, Table::Exact, keys::exact(id, value), heights, reverse))
            .collect::<Result<_>>()?;
        Ok(Box::new(merge(streams, reverse).filter_map(|item| match item {
            Ok((position, value)) => (value == [INDEXED]).then_some(Ok(position)),
            Err(e) => Some(Err(e)),
        })))
    }
}

impl<E: Engine> ScanStore for Store<E> {
    fn scan<'a>(
        &'a self,
        kind: &str,
        key: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<ValueIter<'a>> {
        let snapshot = self.engine.snapshot()?;
        let streams = field_ids_joined(&snapshot, kind, key)?
            .into_iter()
            .map(|id| scan_field(&snapshot, id, heights, reverse))
            .collect::<Result<_>>()?;
        Ok(Box::new(merge(streams, reverse).filter_map(|item| match item {
            Ok((position, mut value)) => (value.first() == Some(&INDEXED)).then(|| {
                value.remove(0);
                Ok((position, String::from_utf8(value).map_err(storage)?))
            }),
            Err(e) => Some(Err(e)),
        })))
    }

    fn tx_positions<'a>(&'a self, heights: (u64, u64), reverse: bool) -> Result<PositionIter<'a>> {
        if heights.0 > heights.1 {
            return Ok(Box::new(std::iter::empty()));
        }
        let (first, last) = keys::height_bounds(&[], heights);
        let blocks = self.engine.snapshot()?.range(Table::TxCount, &first, &last, reverse)?;
        Ok(Box::new(blocks.flat_map(move |item| {
            let block = item.and_then(|(k, v)| Ok((keys::be64(&k)?, keys::be32(&v)?)));
            let (count, failed) = match &block {
                Ok((_, count)) => (*count, None),
                Err(_) => (0, block.as_ref().err().map(|e| storage(e))),
            };
            let height = block.map_or(0, |(height, _)| height);
            (0..count)
                .map(move |i| {
                    let index = if reverse { count - 1 - i } else { i };
                    Ok(Position { height, tx: Some(index), event: None })
                })
                .chain(failed.map(Err))
        })))
    }
}

/// Raw entries of one posting list or field, with the rest of the value.
fn postings(
    snapshot: &impl Snapshot,
    table: Table,
    prefix: Vec<u8>,
    heights: (u64, u64),
    reverse: bool,
) -> Result<Stream<Vec<u8>>> {
    if heights.0 > heights.1 {
        return Ok(Box::new(std::iter::empty()));
    }
    let (first, last) = keys::height_bounds(&prefix, heights);
    let at = prefix.len();
    let entries = snapshot.range(table, &first, &last, reverse)?;
    Ok(Box::new(entries.map(move |item| {
        let (key, value) = item?;
        Ok((keys::position(&key, at)?, value))
    })))
}

fn scan_field(
    snapshot: &impl Snapshot,
    id: u32,
    heights: (u64, u64),
    reverse: bool,
) -> Result<Stream<Vec<u8>>> {
    postings(snapshot, Table::Scan, id.to_be_bytes().to_vec(), heights, reverse)
}

fn field_id(snapshot: &impl Snapshot, key: &str, kind: &str) -> Result<Option<u32>> {
    let value = snapshot.get(Table::Field, &keys::field(key, kind))?;
    value.map(|v| keys::be32(&v)).transpose()
}

/// Every field whose `kind.key` is the same string. Event types and attribute
/// keys may both contain dots, and Go indexes only the joined string.
fn field_ids_joined(snapshot: &impl Snapshot, kind: &str, key: &str) -> Result<Vec<u32>> {
    let joined = format!("{kind}.{key}");
    let mut ids = Vec::new();
    for (dot, _) in joined.match_indices('.') {
        ids.extend(field_id(snapshot, &joined[dot + 1..], &joined[..dot])?);
    }
    Ok(ids)
}

/// Every field with this attribute key, whatever the event type.
// shortcut: opens one stream per event type that uses the key; add a posting
// list without the type if a key ever has thousands of them.
fn field_ids_of(snapshot: &impl Snapshot, key: &str) -> Result<Vec<u32>> {
    let first = keys::fields_of(key);
    let mut last = first.clone();
    last.extend_from_slice(&[0xff; 34]);
    snapshot.range(Table::Field, &first, &last, false)?.map(|item| keys::be32(&item?.1)).collect()
}

fn read_coverage(snapshot: &impl Snapshot) -> Result<Vec<(u64, u64)>> {
    let bytes = snapshot.get(Table::Meta, META_COVERAGE)?.unwrap_or_default();
    bytes
        .chunks(16)
        .map(|r| {
            let (from, to) = r.split_at_checked(8).ok_or_else(|| storage("bad coverage"))?;
            Ok((keys::be64(from)?, keys::be64(to)?))
        })
        .collect()
}

/// Adds one height and joins ranges that touch.
fn cover(ranges: &mut Vec<(u64, u64)>, height: u64) {
    let i = ranges.partition_point(|r| r.1 < height);
    if ranges.get(i).is_some_and(|r| r.0 <= height) {
        return;
    }
    ranges.insert(i, (height, height));
    if ranges.get(i + 1).is_some_and(|next| next.0 == height + 1) {
        ranges[i].1 = ranges.remove(i + 1).1;
    }
    if i > 0 && ranges[i - 1].1 + 1 == height {
        ranges[i - 1].1 = ranges.remove(i).1;
    }
}

/// One place a transaction hash was included.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
struct Inclusion {
    // Compared first: a successful inclusion replaces any failed one.
    ok: bool,
    height: u64,
    index: u32,
}

/// The inclusion a hash lookup returns: the highest successful one, or the
/// highest one if all failed. Arrival order does not matter, so a backfill
/// gives the same answer as following the chain.
fn canonical(inclusions: &[Inclusion]) -> Option<Inclusion> {
    inclusions.iter().max().copied()
}

fn decode_inclusions(bytes: &[u8]) -> Result<Vec<Inclusion>> {
    bytes
        .chunks(13)
        .map(|c| match c.len() {
            13 => Ok(Inclusion {
                ok: c[0] == 1,
                height: keys::be64(&c[1..9])?,
                index: keys::be32(&c[9..])?,
            }),
            _ => Err(storage("bad transaction inclusion")),
        })
        .collect()
}

/// The string a JSON string literal decodes to, or `None` for other values.
fn json_string(raw: &str) -> Option<String> {
    let raw = raw.trim();
    if !raw.starts_with('"') {
        return None;
    }
    serde_json::from_str(raw).ok()
}

/// Entries of one `append`, on top of the state it started from.
struct Batch<S> {
    snapshot: S,
    entries: Vec<Entry>,
    links: HashMap<u64, Vec<u8>>,
    fields: HashMap<(String, String), u32>,
    next_field: u32,
    hashes: BTreeMap<[u8; 32], Vec<Inclusion>>,
    coverage: Vec<(u64, u64)>,
    chain_id: Option<String>,
}

impl<S: Snapshot> Batch<S> {
    fn new(snapshot: S) -> Result<Self> {
        let chain_id = snapshot.get(Table::Meta, META_CHAIN)?;
        let next_field = snapshot.get(Table::Meta, META_FIELDS)?;
        Ok(Self {
            entries: Vec::new(),
            links: HashMap::new(),
            fields: HashMap::new(),
            next_field: next_field.map_or(Ok(0), |v| keys::be32(&v))?,
            hashes: BTreeMap::new(),
            coverage: read_coverage(&snapshot)?,
            chain_id: chain_id.map(String::from_utf8).transpose().map_err(storage)?,
            snapshot,
        })
    }

    fn put(&mut self, table: Table, key: Vec<u8>, value: Vec<u8>) {
        self.entries.push(Entry { table, key, value });
    }

    /// Hash and parent hash of an indexed height.
    fn link(&self, height: u64) -> Result<Option<Vec<u8>>> {
        match self.links.get(&height) {
            Some(link) => Ok(Some(link.clone())),
            None => self.snapshot.get(Table::Link, &height.to_be_bytes()),
        }
    }

    fn add(&mut self, block: &BlockRecord) -> Result<()> {
        let height = block.height;
        if height == 0 || height == u64::MAX {
            return Err(Error::Source(format!("invalid block height {height}")));
        }
        match &self.chain_id {
            Some(id) if *id != block.chain_id => {
                let got = &block.chain_id;
                return Err(Error::Source(format!("block of chain {got}, index of chain {id}")));
            }
            Some(_) => {}
            None => {
                self.chain_id = Some(block.chain_id.clone());
                self.put(Table::Meta, META_CHAIN.to_vec(), block.chain_id.clone().into_bytes());
            }
        }
        if let Some(link) = self.link(height)? {
            return if link[..32] == block.hash { Ok(()) } else { Err(Error::Conflict(height)) };
        }
        let below = self.link(height - 1)?;
        let above = self.link(height + 1)?;
        if below.is_some_and(|l| l[..32] != block.parent_hash)
            || above.is_some_and(|l| l[32..] != block.hash)
        {
            return Err(Error::Conflict(height));
        }
        if let Some((i, tx)) = block.txs.iter().enumerate().find(|(i, t)| t.index as usize != *i) {
            let got = tx.index;
            return Err(Error::Source(format!("height {height}: transaction {i} has index {got}")));
        }

        let link = [block.hash, block.parent_hash].concat();
        self.links.insert(height, link.clone());
        self.put(Table::Link, height.to_be_bytes().to_vec(), link);
        cover(&mut self.coverage, height);

        let header = BlockRecord {
            chain_id: block.chain_id.clone(),
            txs: Vec::new(),
            block_events: block.block_events.clone(),
            ..*block
        };
        self.put(Table::Block, height.to_be_bytes().to_vec(), codec::encode(&header)?);
        self.index_events(height, None, &block.block_events)?;

        if !block.txs.is_empty() {
            let count = (block.txs.len() as u32).to_be_bytes().to_vec();
            self.put(Table::TxCount, height.to_be_bytes().to_vec(), count);
        }
        for tx in &block.txs {
            self.put(Table::Tx, keys::tx(height, tx.index), codec::encode(tx)?);
            let inclusion = Inclusion { ok: tx.code == 0, height, index: tx.index };
            self.hashes.entry(tx.hash).or_default().push(inclusion);
            self.index_events(height, Some(tx.index), &tx.events)?;
        }
        Ok(())
    }

    fn index_events(&mut self, height: u64, tx: Option<u32>, events: &[Event]) -> Result<()> {
        for (event_index, event) in events.iter().enumerate() {
            let at = |prefix| keys::with_position(prefix, height, tx, event_index as u32);
            let id = self.field(&event.kind, "")?;
            let key = [at(id.to_be_bytes().to_vec()), vec![0; 4]].concat();
            self.put(Table::Scan, key, vec![UNINDEXED]);

            for (number, attribute) in event.attributes.iter().enumerate() {
                if attribute.key.is_empty() {
                    continue;
                }
                let flag = if searchable(&event.kind, &attribute.key, tx) && attribute.index {
                    INDEXED
                } else {
                    UNINDEXED
                };
                let id = self.field(&event.kind, &attribute.key)?;
                let value = &attribute.value;
                self.put(Table::Exact, at(keys::exact(id, value)), vec![flag]);
                if let Some(decoded) = json_string(value) {
                    if *value != format!("\"{decoded}\"") {
                        self.put(Table::Exact, at(keys::json(id, &decoded)), vec![flag]);
                    }
                }
                let mut key = at(id.to_be_bytes().to_vec());
                key.extend_from_slice(&(number as u32).to_be_bytes());
                self.put(Table::Scan, key, [&[flag], value.as_bytes()].concat());
            }
        }
        Ok(())
    }

    fn field(&mut self, kind: &str, key: &str) -> Result<u32> {
        let name = (kind.to_string(), key.to_string());
        if let Some(id) = self.fields.get(&name) {
            return Ok(*id);
        }
        let id = match field_id(&self.snapshot, key, kind)? {
            Some(id) => id,
            None => {
                let id = self.next_field;
                self.next_field = id.checked_add(1).ok_or_else(|| storage("too many fields"))?;
                self.put(Table::Field, keys::field(key, kind), id.to_be_bytes().to_vec());
                id
            }
        };
        self.fields.insert(name, id);
        Ok(id)
    }

    /// The sorted entries to commit, or `None` if every block was known.
    fn finish(mut self) -> Result<Option<Vec<Entry>>> {
        if self.links.is_empty() {
            return Ok(None);
        }
        for (hash, mut inclusions) in std::mem::take(&mut self.hashes) {
            if let Some(known) = self.snapshot.get(Table::Hash, &hash)? {
                inclusions.extend(decode_inclusions(&known)?);
            }
            let chosen = canonical(&inclusions);
            let mut value = Vec::with_capacity(13 * inclusions.len());
            for inclusion in inclusions {
                value.push(inclusion.ok as u8);
                let key = keys::tx(inclusion.height, inclusion.index);
                value.extend_from_slice(&key);
                // A replaced inclusion can never become the chosen one again.
                if Some(inclusion) != chosen {
                    self.put(Table::Superseded, key, Vec::new());
                }
            }
            self.put(Table::Hash, hash.to_vec(), value);
        }
        let coverage = std::mem::take(&mut self.coverage);
        let coverage = coverage.iter().flat_map(|r| [r.0.to_be_bytes(), r.1.to_be_bytes()]);
        self.put(Table::Meta, META_COVERAGE.to_vec(), coverage.flatten().collect());
        self.put(Table::Meta, META_FIELDS.to_vec(), self.next_field.to_be_bytes().to_vec());

        // The highest value of an equal key wins, so an event that repeats an
        // attribute counts as indexed if any of the repeats is.
        self.entries.sort_unstable_by(|a, b| {
            (a.table, &a.key, &b.value).cmp(&(b.table, &b.key, &a.value))
        });
        self.entries.dedup_by(|a, b| a.table == b.table && a.key == b.key);
        Ok(Some(self.entries))
    }
}

/// Go indexes only events with a type, and reserves the names that queries use
/// for the hash and the height.
fn searchable(kind: &str, key: &str, tx: Option<u32>) -> bool {
    let reserved = match tx {
        Some(_) => kind == "tx" && (key == "hash" || key == "height"),
        None => kind == "block" && key == "height",
    };
    !kind.is_empty() && !reserved
}
