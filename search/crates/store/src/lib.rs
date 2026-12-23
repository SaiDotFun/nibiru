//! Durable search index: records, transaction hashes, event attributes and
//! coverage, written together.
//!
//! Exact searches read posting lists. Scans use posting lists to find the
//! blocks and transactions that have the attribute, and read the values from
//! the stored records. Storing them again would double the index.

mod batch;
mod engine;
mod keys;
mod merge;
mod posting;
#[cfg(test)]
mod store_test;

use std::collections::{BTreeMap, HashSet};
use std::hash::{BuildHasher, RandomState};
use std::path::Path;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};

use nibiru_search_codec::{
    decode_head, decode_tx, require, BlockHead, Coverage,
};
use nibiru_search_query::{EventsOf, PositionIter, ScanStore, ValueIter};
use nibiru_search_types::{
    BlockRecord, Error, Event, Position, Result, SearchStore, TxRecord,
};

use batch::Batch;
use engine::storage;
pub use engine::{Engine, Entry, EntryIter, Fjall, Snapshot, Table};
use keys::Term;
use merge::{merge, Stream};
use posting::{json_string, searchable, Rows};

const VERSION: &[u8] = &[2];
const META_VERSION: &[u8] = b"version";
const META_SECRET: &[u8] = b"term_secret";
const META_CHAIN: &[u8] = b"chain_id";
const META_COVERAGE: &[u8] = b"coverage";
const META_UNCONFIRMED: &[u8] = b"unconfirmed";

pub struct Store<E> {
    engine: E,
    /// Held from reading the current state until the commit that depends on it.
    writer: Mutex<()>,
    /// Held while `tidy` rewrites a window.
    tidying: Mutex<()>,
    /// Keys the hash in `keys::Term`.
    secret: Vec<u8>,
    scanned: Arc<AtomicU64>,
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
        let snapshot = engine.snapshot()?;
        let secret = match snapshot.get(Table::Meta, META_VERSION)? {
            Some(v) if v == VERSION => {
                snapshot
                    .get(Table::Meta, META_SECRET)?
                    .ok_or_else(|| storage("index without its term secret"))?
            }
            Some(v) => {
                return Err(storage(format!("unsupported index version {v:?}")))
            }
            None => {
                // The standard library seeds each `RandomState` from the system.
                let random =
                    |i: u8| RandomState::new().hash_one(i).to_be_bytes();
                let secret = [random(0), random(1)].concat();
                engine.commit(vec![
                    Entry::put(Table::Meta, META_SECRET, secret.clone()),
                    Entry::put(Table::Meta, META_VERSION, VERSION),
                ])?;
                secret
            }
        };
        Ok(Self {
            engine,
            writer: Mutex::new(()),
            tidying: Mutex::new(()),
            secret,
            scanned: Arc::default(),
        })
    }

    pub fn engine(&self) -> &E {
        &self.engine
    }

    /// How many posting rows, block heads and transactions searches have read
    /// since the store was opened.
    pub fn scanned(&self) -> u64 {
        self.scanned.load(Ordering::Relaxed)
    }

    /// The lowest height that may hold a block no later header has confirmed.
    /// `None` when there is none, as in an index that never used a stream.
    pub fn unconfirmed(&self) -> Result<Option<u64>> {
        let snapshot = self.engine.snapshot()?;
        let mark = snapshot.get(Table::Meta, META_UNCONFIRMED)?;
        mark.map(|bytes| keys::be64(&bytes)).transpose()
    }

    /// Returns once the mark is on disk.
    pub fn set_unconfirmed(&self, height: Option<u64>) -> Result<()> {
        self.engine.commit(vec![match height {
            Some(h) => {
                Entry::put(Table::Meta, META_UNCONFIRMED, h.to_be_bytes())
            }
            None => Entry::delete(Table::Meta, META_UNCONFIRMED),
        }])
    }

    pub fn engine_mut(&mut self) -> &mut E {
        &mut self.engine
    }

    /// The block without its transactions, or `None` if the height is not
    /// indexed.
    pub fn block_head(&self, height: u64) -> Result<Option<BlockHead>> {
        self.scanned.fetch_add(1, Ordering::Relaxed);
        let bytes = self
            .engine
            .snapshot()?
            .get(Table::Block, &height.to_be_bytes())?;
        Ok(bytes.map(|b| decode_head(&b)).transpose()?)
    }

    /// The block and its transactions, or `None` if the height is not indexed.
    pub fn block(&self, height: u64) -> Result<Option<BlockRecord>> {
        read_block(&self.engine.snapshot()?, height)
    }

    /// Streams the events one condition selects, each once, in chain order.
    /// `Kind` and `Key` read the block or transaction of each match.
    pub fn events<'a>(
        &'a self,
        by: EventKey<'_>,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>> {
        let snapshot = self.engine.snapshot()?;
        let list = |term: Term| self.postings(&snapshot, term, heights, reverse);
        let mut lists = Vec::new();
        match by {
            EventKey::Kind(kind) => {
                let kind = kind.to_string();
                let found = list(Term::Kind(&kind))?;
                return Ok(
                    self.matching(found, reverse, move |e, _| e.kind == kind)
                );
            }
            EventKey::Key(key) => {
                for kind in kinds_with(&snapshot, key)? {
                    lists.push(list(Term::Field(&kind, key))?);
                }
                let key = key.to_string();
                let has = move |e: &Event, _| {
                    e.attributes.iter().any(|a| a.key == key)
                };
                return Ok(self.matching(merge(lists, reverse), reverse, has));
            }
            EventKey::Value { key, value } => {
                for kind in kinds_with(&snapshot, key)? {
                    lists.push(list(Term::Value(&kind, key, value))?);
                }
            }
            EventKey::Json { key, value } => {
                // The usual encoding is found through its raw value.
                let usual = format!("\"{value}\"");
                let usual = (json_string(&usual).as_deref() == Some(value))
                    .then_some(usual);
                for kind in kinds_with(&snapshot, key)? {
                    if let Some(raw) = &usual {
                        lists.push(list(Term::Value(&kind, key, raw))?);
                    }
                    lists.push(list(Term::Json(&kind, key, value))?);
                }
            }
        }
        Ok(Box::new(once(merge(lists, reverse))))
    }

    /// Positions of a term with their `index` flags. Holds one row, which covers
    /// at most one window.
    fn postings(
        &self,
        snapshot: &impl Snapshot,
        term: Term<'_>,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<Stream<bool>> {
        let term = term.key(&self.secret);
        let scanned = self.scanned.clone();
        let (from, to) = (heights.0, heights.1.min(keys::MAX_HEIGHT));
        if from > to {
            return Ok(Box::new(std::iter::empty()));
        }
        // A row that starts earlier in the same window may reach into the range.
        let first = keys::posting(&term, from - from % keys::WINDOW);
        let rows = snapshot.range(
            Table::Posting,
            &first,
            &keys::posting(&term, to),
            reverse,
        )?;
        Ok(Box::new(rows.flat_map(move |item| {
            scanned.fetch_add(1, Ordering::Relaxed);
            let row = item.and_then(|(key, value)| {
                let mut row =
                    posting::decode(keys::posting_height(&key)?, &value)?;
                row.retain(|(p, _)| from <= p.height && p.height <= to);
                if reverse {
                    row.reverse();
                }
                Ok(row)
            });
            match row {
                Ok(row) => row.into_iter().map(Ok).collect(),
                Err(e) => vec![Err(e)],
            }
        })))
    }

    /// Reads each listed block or transaction and yields its events that pass
    /// `test`, which also gets the transaction index.
    fn matching<'a>(
        &'a self,
        found: Stream<bool>,
        reverse: bool,
        test: impl Fn(&Event, Option<u32>) -> bool + 'a,
    ) -> PositionIter<'a> {
        Box::new(self.with_events(found, reverse).filter_map(move |item| {
            match item {
                Ok((position, event)) => {
                    test(&event, position.tx).then_some(Ok(position))
                }
                Err(e) => Some(Err(e)),
            }
        }))
    }

    /// Every event of the listed blocks and transactions. Holds one record.
    fn with_events<'a>(
        &'a self,
        found: Stream<bool>,
        reverse: bool,
    ) -> impl Iterator<Item = Result<(Position, Event)>> + 'a {
        once(found).flat_map(move |item| {
            let events = item.and_then(|at| {
                let events = match at.tx {
                    Some(index) => {
                        self.tx(at.height, index)?.map(|tx| tx.events)
                    }
                    None => {
                        self.block_head(at.height)?.map(|head| head.block_events)
                    }
                };
                let events = events
                    .ok_or_else(|| storage("posting without its record"))?;
                let mut events: Vec<_> = events
                    .into_iter()
                    .enumerate()
                    .map(|(i, e)| {
                        Ok((
                            Position {
                                event: Some(i as u32),
                                ..at
                            },
                            e,
                        ))
                    })
                    .collect();
                if reverse {
                    events.reverse();
                }
                Ok(events)
            });
            events.unwrap_or_else(|e| vec![Err(e)])
        })
    }

    /// Joins the posting rows that separate appends left in one finished
    /// window. Returns `false` when there is nothing to do. A search reads one
    /// row per append in the window until then, so call this when idle. It does
    /// not block appends or searches.
    pub fn tidy(&self) -> Result<bool> {
        let _tidying = self.tidying.lock().unwrap_or_else(|e| e.into_inner());
        let snapshot = self.engine.snapshot()?;
        let covered = read_coverage(&snapshot)?.heights();
        let mut windows: BTreeMap<u64, Vec<u64>> = BTreeMap::new();
        for item in snapshot.range(Table::Run, &[], &[0xff; 8], false)? {
            let first = keys::be64(&item?.0)?;
            windows.entry(first / keys::WINDOW).or_default().push(first);
        }
        let heights = |window: u64| {
            let first = window * keys::WINDOW;
            // There is no block at height zero.
            (first.max(1), first + keys::WINDOW - 1)
        };
        let finished = windows.into_iter().find(|(window, _)| {
            let (first, last) = heights(*window);
            require(&covered, first, last).is_ok()
        });
        let Some((window, runs)) = finished else {
            return Ok(false);
        };

        let (first, last) = heights(window);
        let mut rows = Rows::default();
        for height in first..=last {
            let block = read_block(&snapshot, height)?.ok_or_else(|| {
                storage(format!("covered height {height} has no block"))
            })?;
            rows.add(&self.secret, &block);
        }
        let mut entries: Vec<_> = runs
            .iter()
            .map(|first| Entry::delete(Table::Run, first.to_be_bytes()))
            .collect();
        for (term, row) in rows.0 {
            // Each run wrote one row, under the first height with the term.
            let mut old: Vec<(usize, u64)> = row
                .positions()?
                .iter()
                .map(|(p, _)| {
                    (runs.partition_point(|run| *run <= p.height), p.height)
                })
                .collect();
            old.dedup_by_key(|(run, _)| *run);
            if old.len() > 1 {
                let key = keys::posting(&term, row.first);
                entries.push(Entry::put(Table::Posting, key, row.encode()));
                for (_, height) in &old[1..] {
                    entries.push(Entry::delete(
                        Table::Posting,
                        keys::posting(&term, *height),
                    ));
                }
            }
        }
        entries
            .sort_unstable_by(|a, b| (a.table, &a.key).cmp(&(b.table, &b.key)));
        self.engine.commit(entries)?;
        Ok(true)
    }
}

impl<E: Engine> SearchStore for Store<E> {
    fn coverage(&self) -> Result<Vec<(u64, u64)>> {
        Ok(read_coverage(&self.engine.snapshot()?)?.heights())
    }

    fn append(&self, blocks: &[BlockRecord]) -> Result<()> {
        // The lock guards no data, so a panic elsewhere leaves nothing broken.
        let _writer = self.writer.lock().unwrap_or_else(|e| e.into_inner());
        let mut batch = Batch::new(self.engine.snapshot()?, &self.secret)?;
        let mut blocks: Vec<_> = blocks.iter().collect();
        blocks.sort_by_key(|b| b.height);
        for block in blocks {
            batch.add(block)?;
        }
        match batch.finish() {
            Some(entries) => self.engine.commit(entries),
            None => Ok(()),
        }
    }

    /// Fails with `NotCovered` if the height is not indexed.
    fn tx(&self, height: u64, index: u32) -> Result<Option<TxRecord>> {
        self.scanned.fetch_add(1, Ordering::Relaxed);
        let snapshot = self.engine.snapshot()?;
        match snapshot.get(Table::Tx, &keys::tx(height, index))? {
            Some(bytes) => Ok(Some(decode_tx(&bytes)?)),
            None if snapshot
                .get(Table::Block, &height.to_be_bytes())?
                .is_some() =>
            {
                Ok(None)
            }
            None => Err(Error::NotCovered {
                from: height,
                to: height,
            }),
        }
    }

    /// `None` means the hash is not in any indexed block. Compare `coverage`
    /// with the chain before reporting that the transaction does not exist.
    fn tx_by_hash(&self, hash: &[u8; 32]) -> Result<Option<(u64, TxRecord)>> {
        let snapshot = self.engine.snapshot()?;
        let Some(bytes) = snapshot.get(Table::Hash, hash)? else {
            return Ok(None);
        };
        let height = keys::be64(bytes.get(..8).unwrap_or_default())?;
        let bytes = snapshot
            .get(Table::Tx, &bytes)?
            .ok_or_else(|| storage("transaction hash without its record"))?;
        Ok(Some((height, decode_tx(&bytes)?)))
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
        let lists = splits(&snapshot, kind, key)?
            .iter()
            .map(|(kind, key)| {
                self.postings(
                    &snapshot,
                    Term::Value(kind, key, value),
                    heights,
                    reverse,
                )
            })
            .collect::<Result<_>>()?;
        Ok(Box::new(merge(lists, reverse).filter_map(
            |item| match item {
                Ok((position, indexed)) => indexed.then_some(Ok(position)),
                Err(e) => Some(Err(e)),
            },
        )))
    }
}

impl<E: Engine> ScanStore for Store<E> {
    fn scan<'a>(
        &'a self,
        events: EventsOf,
        kind: &str,
        key: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<ValueIter<'a>> {
        let snapshot = self.engine.snapshot()?;
        let splits = splits(&snapshot, kind, key)?;
        let lists = splits
            .iter()
            .map(|(kind, key)| {
                self.postings(
                    &snapshot,
                    Term::Field(kind, key),
                    heights,
                    reverse,
                )
            })
            .collect::<Result<_>>()?;
        // Skips the other records before reading them.
        let wanted =
            Box::new(merge(lists, reverse).filter(move |item| match item {
                Ok((at, _)) => {
                    at.tx.is_some() == (events == EventsOf::Transactions)
                }
                Err(_) => true,
            }));
        let values = self.with_events(wanted, reverse).flat_map(move |item| {
            let (at, event) = match item {
                Ok(found) => found,
                Err(e) => return vec![Err(e)],
            };
            let Some((kind, key)) =
                splits.iter().find(|(kind, _)| *kind == event.kind)
            else {
                return Vec::new();
            };
            let same = event.attributes.into_iter().filter(|a| {
                a.index && a.key == *key && searchable(kind, key, at.tx)
            });
            same.map(|a| Ok((at, a.value))).collect()
        });
        Ok(Box::new(values))
    }

    fn tx_positions<'a>(
        &'a self,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>> {
        if heights.0 > heights.1 {
            return Ok(Box::new(std::iter::empty()));
        }
        let (first, last) = (heights.0.to_be_bytes(), heights.1.to_be_bytes());
        let blocks = self.engine.snapshot()?.range(
            Table::TxCount,
            &first,
            &last,
            reverse,
        )?;
        Ok(Box::new(blocks.flat_map(move |item| {
            let block =
                item.and_then(|(k, v)| Ok((keys::be64(&k)?, keys::be32(&v)?)));
            let (count, failed) = match &block {
                Ok((_, count)) => (*count, None),
                Err(_) => (0, block.as_ref().err().map(storage)),
            };
            let height = block.map_or(0, |(height, _)| height);
            (0..count)
                .map(move |i| {
                    let index = if reverse { count - 1 - i } else { i };
                    Ok(Position {
                        height,
                        tx: Some(index),
                        event: None,
                    })
                })
                .chain(failed.map(Err))
        })))
    }

    /// Adds the counts of whole rows. Decodes a row only if the range cuts it or
    /// its window holds a superseded transaction, which its count includes.
    fn count_txs(
        &self,
        kind: &str,
        key: &str,
        value: &str,
        heights: (u64, u64),
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Option<u64>> {
        let snapshot = self.engine.snapshot()?;
        let splits = splits(&snapshot, kind, key)?;
        let (kind, key) = match &splits[..] {
            [] => return Ok(Some(0)),
            [split] => split,
            // A transaction can have the value under both names.
            _ => return Ok(None),
        };
        let (from, to) = (heights.0, heights.1.min(keys::MAX_HEIGHT));
        if from > to {
            return Ok(Some(0));
        }
        let term = Term::Value(kind, key, value).key(&self.secret);
        let start = from - from % keys::WINDOW;
        let rows = snapshot.range(
            Table::Posting,
            &keys::posting(&term, start),
            &keys::posting(&term, to),
            false,
        )?;
        let mut superseded = snapshot
            .range(
                Table::Superseded,
                &keys::tx(from, 0),
                &keys::tx(to, u32::MAX),
                false,
            )?
            .map(|item| -> Result<(u64, u32)> {
                let (height, index) =
                    item.map(|(key, _)| key)?.split_at_checked(8).map_or_else(
                        || Err(storage("bad superseded key")),
                        |(height, index)| {
                            Ok((keys::be64(height)?, keys::be32(index)?))
                        },
                    )?;
                Ok((height, index))
            })
            .peekable();
        // The superseded transactions of the window that is being read.
        let mut window = start / keys::WINDOW;
        let mut excluded: HashSet<(u64, u32)> = HashSet::new();
        let mut total = 0;
        for row in rows {
            check()?;
            self.scanned.fetch_add(1, Ordering::Relaxed);
            let (row_key, row) = row?;
            let first = keys::posting_height(&row_key)?;
            if first / keys::WINDOW != window {
                window = first / keys::WINDOW;
                excluded.clear();
            }
            while let Some(item) = superseded.next_if(
                |item| !matches!(item, Ok((h, _)) if h / keys::WINDOW > window),
            ) {
                // A rare value can leave many of these to pass over.
                check()?;
                let at = item?;
                if at.0 / keys::WINDOW == window {
                    excluded.insert(at);
                }
            }
            let last = window * keys::WINDOW + keys::WINDOW - 1;
            if from <= first && last <= to && excluded.is_empty() {
                total += posting::count(&row)?;
                continue;
            }
            let mut counted = None;
            for (at, indexed) in posting::decode(first, &row)? {
                let Some(tx) =
                    at.tx.filter(|_| indexed).map(|tx| (at.height, tx))
                else {
                    continue;
                };
                let within = from <= at.height && at.height <= to;
                if within && counted != Some(tx) && !excluded.contains(&tx) {
                    total += 1;
                    counted = Some(tx);
                }
            }
        }
        Ok(Some(total))
    }

    fn is_canonical(&self, height: u64, index: u32) -> Result<bool> {
        let key = keys::tx(height, index);
        Ok(self
            .engine
            .snapshot()?
            .get(Table::Superseded, &key)?
            .is_none())
    }
}

/// Positions without their flags or repeats.
fn once(found: Stream<bool>) -> impl Iterator<Item = Result<Position>> {
    let mut last = None;
    found.filter_map(move |item| match item {
        Ok((position, _)) => {
            (last.replace(position) != Some(position)).then_some(Ok(position))
        }
        Err(e) => Some(Err(e)),
    })
}

/// The event types that use an attribute key.
// shortcut: event search opens one list per type; add terms without the type
// if a key ever has thousands of them.
fn kinds_with(snapshot: &impl Snapshot, key: &str) -> Result<Vec<String>> {
    let first = keys::fields_of(key);
    let last = [&first[..], &[0xff; 16]].concat();
    let fields = snapshot.range(Table::Field, &first, &last, false)?;
    fields
        .map(|item| String::from_utf8(item?.1).map_err(storage))
        .collect()
}

/// Every known event type and attribute key that join to the same `kind.key`.
/// Both may contain dots, and Go indexes only the joined string.
fn splits(
    snapshot: &impl Snapshot,
    kind: &str,
    key: &str,
) -> Result<Vec<(String, String)>> {
    let joined = format!("{kind}.{key}");
    let mut found = Vec::new();
    for (dot, _) in joined.match_indices('.') {
        let (kind, key) = (&joined[..dot], &joined[dot + 1..]);
        if snapshot
            .get(Table::Field, &keys::field(key, kind))?
            .is_some()
        {
            found.push((kind.to_string(), key.to_string()));
        }
    }
    Ok(found)
}

fn read_block(
    snapshot: &impl Snapshot,
    height: u64,
) -> Result<Option<BlockRecord>> {
    let Some(bytes) = snapshot.get(Table::Block, &height.to_be_bytes())? else {
        return Ok(None);
    };
    let txs = snapshot
        .range(
            Table::Tx,
            &keys::tx(height, 0),
            &keys::tx(height, u32::MAX),
            false,
        )?
        .map(|item| Ok(decode_tx(&item?.1)?))
        .collect::<Result<_>>()?;
    Ok(Some(decode_head(&bytes)?.into_block(txs)))
}

fn read_coverage(snapshot: &impl Snapshot) -> Result<Coverage> {
    match snapshot.get(Table::Meta, META_COVERAGE)? {
        Some(bytes) => Ok(Coverage::decode(&bytes)?),
        None => Ok(Coverage::default()),
    }
}
