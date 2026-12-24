//! An in-memory store for tests of this crate and of the crates that use it.
//! It copies the matching positions of each scan, unlike a real store.

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::sync::{RwLock, RwLockReadGuard};

use nibiru_search_codec::{Coverage, Link};
use nibiru_search_types::{
    BlockRecord, Error, Position, Result, SearchStore, TxRecord,
};

use crate::scan::{EventsOf, PositionIter, ScanStore, ValueIter};

#[derive(Default)]
pub struct MemStore(RwLock<Inner>);

#[derive(Clone, Default)]
struct Inner {
    coverage: Coverage,
    blocks: BTreeMap<u64, BlockRecord>,
    /// (kind.key, value, position)
    by_value: BTreeSet<(String, String, Position)>,
    /// (kind.key, position, value)
    by_position: BTreeSet<(String, Position, String)>,
    /// The inclusion that each hash resolves to, and all others.
    canonical: HashMap<[u8; 32], (u64, u32)>,
    superseded: BTreeSet<(u64, u32)>,
}

impl MemStore {
    fn read(&self) -> Result<RwLockReadGuard<'_, Inner>> {
        self.0.read().map_err(|e| Error::Storage(e.to_string()))
    }
}

impl Inner {
    fn insert(&mut self, block: &BlockRecord) -> Result<()> {
        let blocks = &self.blocks;
        let stored = |height: u64| {
            let block = blocks.get(&height);
            block
                .map(|b| b.hash)
                .ok_or_else(|| Error::Storage(format!("no block {height}")))
        };
        if !self.coverage.insert(Link::from(block), stored)? {
            return Ok(());
        }
        let height = block.height;
        for (i, event) in block.block_events.iter().enumerate() {
            self.index(
                Position {
                    height,
                    tx: None,
                    event: Some(i as u32),
                },
                event,
            );
        }
        for tx in &block.txs {
            for (i, event) in tx.events.iter().enumerate() {
                self.index(
                    Position {
                        height,
                        tx: Some(tx.index),
                        event: Some(i as u32),
                    },
                    event,
                );
            }
        }
        self.blocks.insert(height, block.clone());
        for tx in &block.txs {
            let at = (height, tx.index);
            let winner = self.canonical.entry(tx.hash).or_insert(at);
            if *winner != at {
                self.superseded.insert(at.min(*winner));
                *winner = at.max(*winner);
            }
        }
        Ok(())
    }

    fn index(&mut self, position: Position, event: &nibiru_search_types::Event) {
        for a in &event.attributes {
            if a.index && !event.kind.is_empty() && !a.key.is_empty() {
                let tag = format!("{}.{}", event.kind, a.key);
                self.by_value
                    .insert((tag.clone(), a.value.clone(), position));
                self.by_position.insert((tag, position, a.value.clone()));
            }
        }
    }

    fn find(&self, (height, index): (u64, u32)) -> Option<&TxRecord> {
        self.blocks
            .get(&height)?
            .txs
            .iter()
            .find(|tx| tx.index == index)
    }
}

fn first(height: u64) -> Position {
    Position {
        height,
        tx: None,
        event: None,
    }
}

fn stream<'a, T: 'a>(
    mut items: Vec<T>,
    reverse: bool,
) -> Box<dyn Iterator<Item = Result<T>> + 'a> {
    if reverse {
        items.reverse();
    }
    Box::new(items.into_iter().map(Ok))
}

impl SearchStore for MemStore {
    fn coverage(&self) -> Result<Vec<(u64, u64)>> {
        Ok(self.read()?.coverage.heights())
    }

    fn append(&self, blocks: &[BlockRecord]) -> Result<()> {
        let mut inner =
            self.0.write().map_err(|e| Error::Storage(e.to_string()))?;
        // A failed batch leaves nothing behind.
        let mut next = inner.clone();
        blocks.iter().try_for_each(|block| next.insert(block))?;
        *inner = next;
        Ok(())
    }

    fn tx(&self, height: u64, index: u32) -> Result<Option<TxRecord>> {
        Ok(self.read()?.find((height, index)).cloned())
    }

    fn tx_by_hash(&self, hash: &[u8; 32]) -> Result<Option<(u64, TxRecord)>> {
        let inner = self.read()?;
        let at = inner.canonical.get(hash);
        Ok(at.and_then(|&at| Some((at.0, inner.find(at)?.clone()))))
    }

    fn positions<'a>(
        &'a self,
        kind: &str,
        key: &str,
        value: &str,
        (from, to): (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>> {
        let (tag, inner) = (format!("{kind}.{key}"), self.read()?);
        let start = (tag.clone(), value.to_owned(), first(from));
        let items = inner.by_value.range(start..);
        let items = items
            .take_while(|(t, v, p)| *t == tag && v == value && p.height <= to);
        Ok(stream(items.map(|(_, _, p)| *p).collect(), reverse))
    }
}

impl ScanStore for MemStore {
    fn scan<'a>(
        &'a self,
        events: EventsOf,
        kind: &str,
        key: &str,
        (from, to): (u64, u64),
        reverse: bool,
    ) -> Result<ValueIter<'a>> {
        let (tag, inner) = (format!("{kind}.{key}"), self.read()?);
        let items = inner
            .by_position
            .range((tag.clone(), first(from), String::new())..);
        let items = items
            .take_while(|(t, p, _)| *t == tag && p.height <= to)
            .filter(|(_, p, _)| {
                p.tx.is_some() == (events == EventsOf::Transactions)
            });
        Ok(stream(
            items.map(|(_, p, v)| (*p, v.clone())).collect(),
            reverse,
        ))
    }

    fn tx_positions<'a>(
        &'a self,
        (from, to): (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>> {
        let inner = self.read()?;
        let blocks = inner
            .blocks
            .range(from..)
            .take_while(|(height, _)| **height <= to);
        let items = blocks.flat_map(|(&height, block)| {
            block.txs.iter().map(move |tx| Position {
                height,
                tx: Some(tx.index),
                event: None,
            })
        });
        Ok(stream(items.collect(), reverse))
    }

    fn count_txs(
        &self,
        kind: &str,
        key: &str,
        value: &str,
        heights: (u64, u64),
        _: &dyn Fn() -> Result<()>,
    ) -> Result<Option<u64>> {
        let mut txs = BTreeSet::new();
        for item in self.positions(kind, key, value, heights, false)? {
            let at = item?;
            if let Some(index) = at.tx {
                if self.is_canonical(at.height, index)? {
                    txs.insert((at.height, index));
                }
            }
        }
        Ok(Some(txs.len() as u64))
    }

    fn is_canonical(&self, height: u64, index: u32) -> Result<bool> {
        Ok(!self.read()?.superseded.contains(&(height, index)))
    }
}
