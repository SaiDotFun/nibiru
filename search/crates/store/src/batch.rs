//! The entries of one `append`, on top of the state it started from.

use std::collections::{BTreeMap, HashMap, HashSet};

use nibiru_search_codec::{decode_head, encode_head, encode_tx, Coverage, Link};
use nibiru_search_types::{BlockRecord, Error, Result};

use crate::engine::{storage, Entry, Snapshot, Table};
use crate::posting::Rows;
use crate::{keys, read_coverage, META_CHAIN, META_COVERAGE};

pub struct Batch<'a, S> {
    snapshot: S,
    secret: &'a [u8],
    entries: Vec<Entry>,
    /// Hashes of the blocks this batch adds.
    blocks: HashMap<u64, [u8; 32]>,
    fields: HashSet<Vec<u8>>,
    /// Key of the canonical transaction for each hash this batch touches.
    hashes: BTreeMap<[u8; 32], Vec<u8>>,
    coverage: Coverage,
    chain_id: Option<String>,
    rows: Rows,
    /// First and last height in `rows`.
    run: Option<(u64, u64)>,
}

impl<'a, S: Snapshot> Batch<'a, S> {
    pub fn new(snapshot: S, secret: &'a [u8]) -> Result<Self> {
        let chain_id = snapshot.get(Table::Meta, META_CHAIN)?;
        Ok(Self {
            secret,
            entries: Vec::new(),
            blocks: HashMap::new(),
            fields: HashSet::new(),
            hashes: BTreeMap::new(),
            coverage: read_coverage(&snapshot)?,
            chain_id: chain_id
                .map(String::from_utf8)
                .transpose()
                .map_err(storage)?,
            rows: Rows::default(),
            run: None,
            snapshot,
        })
    }

    /// Blocks must arrive in height order.
    pub fn add(&mut self, block: &BlockRecord) -> Result<()> {
        let height = block.height;
        if height == 0 || height > keys::MAX_HEIGHT {
            return Err(Error::Source(format!("invalid block height {height}")));
        }
        match &self.chain_id {
            Some(id) if *id != block.chain_id => {
                let got = &block.chain_id;
                return Err(Error::Source(format!(
                    "block of chain {got}, index of chain {id}"
                )));
            }
            Some(_) => {}
            None => {
                self.chain_id = Some(block.chain_id.clone());
                self.entries.push(Entry::put(
                    Table::Meta,
                    META_CHAIN,
                    block.chain_id.as_bytes(),
                ));
            }
        }
        if let Some((i, tx)) = block
            .txs
            .iter()
            .enumerate()
            .find(|(i, t)| t.index as usize != *i)
        {
            let got = tx.index;
            return Err(Error::Source(format!(
                "height {height}: transaction {i} has index {got}"
            )));
        }
        let stored_hash = |height: u64| match self.blocks.get(&height) {
            Some(hash) => Ok(*hash),
            None => {
                match self.snapshot.get(Table::Block, &height.to_be_bytes())? {
                    Some(bytes) => Ok(decode_head(&bytes)?.hash),
                    None => Err(storage(format!(
                        "covered height {height} has no block"
                    ))),
                }
            }
        };
        if !self.coverage.insert(Link::from(block), stored_hash)? {
            return Ok(());
        }
        self.blocks.insert(height, block.hash);

        self.entries.push(Entry::put(
            Table::Block,
            height.to_be_bytes(),
            encode_head(block),
        ));
        if !block.txs.is_empty() {
            let count = (block.txs.len() as u32).to_be_bytes();
            self.entries.push(Entry::put(
                Table::TxCount,
                height.to_be_bytes(),
                count,
            ));
        }
        for tx in &block.txs {
            let key = keys::tx(height, tx.index);
            self.entries
                .push(Entry::put(Table::Tx, key.clone(), encode_tx(tx)));
            self.include(tx.hash, key)?;
        }
        self.name_fields(block)?;

        match &mut self.run {
            Some((_, last))
                if *last + 1 == height
                    && !height.is_multiple_of(keys::WINDOW) =>
            {
                *last = height
            }
            _ => {
                self.end_run();
                self.run = Some((height, height));
            }
        }
        self.rows.add(self.secret, block);
        Ok(())
    }

    /// Points the hash at its highest inclusion, as Go does by overwriting the
    /// record. Comparing positions gives a backfill the same answer.
    fn include(&mut self, hash: [u8; 32], position: Vec<u8>) -> Result<()> {
        let known = match self.hashes.get(&hash) {
            Some(known) => Some(known.clone()),
            None => self.snapshot.get(Table::Hash, &hash)?,
        };
        let highest = match known {
            Some(known) => {
                let (lower, higher) = if known < position {
                    (known, position)
                } else {
                    (position, known)
                };
                self.entries.push(Entry::put(Table::Superseded, lower, []));
                higher
            }
            None => position,
        };
        self.hashes.insert(hash, highest);
        Ok(())
    }

    /// Records which event types use each attribute key.
    fn name_fields(&mut self, block: &BlockRecord) -> Result<()> {
        let mut seen = HashSet::new();
        for event in block
            .txs
            .iter()
            .flat_map(|t| &t.events)
            .chain(&block.block_events)
        {
            for a in event.attributes.iter().filter(|a| !a.key.is_empty()) {
                if !seen.insert((&event.kind, &a.key)) {
                    continue;
                }
                let key = keys::field(&a.key, &event.kind);
                if !self.fields.contains(&key) {
                    if self.snapshot.get(Table::Field, &key)?.is_none() {
                        let kind = event.kind.as_bytes();
                        self.entries.push(Entry::put(
                            Table::Field,
                            key.clone(),
                            kind,
                        ));
                    }
                    self.fields.insert(key);
                }
            }
        }
        Ok(())
    }

    fn end_run(&mut self) {
        let Some((first, last)) = self.run.take() else {
            return;
        };
        if last - first + 1 < keys::WINDOW {
            self.entries
                .push(Entry::put(Table::Run, first.to_be_bytes(), []));
        }
        for (term, row) in self.rows.0.drain() {
            let key = keys::posting(&term, row.first);
            self.entries
                .push(Entry::put(Table::Posting, key, row.encode()));
        }
    }

    /// The sorted entries to commit, or `None` if every block was known.
    pub fn finish(mut self) -> Option<Vec<Entry>> {
        if self.blocks.is_empty() {
            return None;
        }
        self.end_run();
        for (hash, position) in std::mem::take(&mut self.hashes) {
            self.entries.push(Entry::put(Table::Hash, hash, position));
        }
        self.entries.push(Entry::put(
            Table::Meta,
            META_COVERAGE,
            self.coverage.encode(),
        ));
        self.entries
            .sort_unstable_by(|a, b| (a.table, &a.key).cmp(&(b.table, &b.key)));
        Some(self.entries)
    }
}
