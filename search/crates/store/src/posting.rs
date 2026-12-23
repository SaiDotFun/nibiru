//! Posting rows. One row lists where a term occurs in a run of consecutive
//! blocks within one window. Each posting is three variable-length integers:
//! heights since the previous posting times two plus the index flag, then the
//! transaction and the event, where zero means none. The key holds the first
//! height. Most terms repeat every block, so most postings take three bytes.
//!
//! A row starts with the number of transactions that have an indexed posting in
//! it, so that a total needs no decoding. Repeated transactions are included.

use std::collections::HashMap;

use nibiru_search_types::{BlockRecord, Event, Position, Result};

use crate::engine::storage;
use crate::keys::{Term, TermKey};

fn push_uint(out: &mut Vec<u8>, mut v: u64) {
    while v >= 0x80 {
        out.push(v as u8 | 0x80);
        v >>= 7;
    }
    out.push(v as u8);
}

fn read_uint(bytes: &mut &[u8]) -> Result<u64> {
    let mut v = 0;
    for shift in (0..64).step_by(7) {
        let (byte, rest) = bytes
            .split_first()
            .ok_or_else(|| storage("posting ends early"))?;
        *bytes = rest;
        v |= u64::from(byte & 0x7f) << shift;
        if byte & 0x80 == 0 {
            return Ok(v);
        }
    }
    Err(storage("posting integer is too long"))
}

/// The number of transactions in a row.
pub fn count(mut row: &[u8]) -> Result<u64> {
    read_uint(&mut row)
}

/// Positions in chain order, each with the attribute's `index` flag.
pub fn decode(first: u64, mut row: &[u8]) -> Result<Vec<(Position, bool)>> {
    read_uint(&mut row)?;
    decode_postings(first, row)
}

fn decode_postings(
    first: u64,
    mut bytes: &[u8],
) -> Result<Vec<(Position, bool)>> {
    let mut height = first;
    let mut out = Vec::with_capacity(bytes.len() / 3);
    while !bytes.is_empty() {
        let head = read_uint(&mut bytes)?;
        height = height
            .checked_add(head >> 1)
            .ok_or_else(|| storage("bad posting height"))?;
        let mut part = || -> Result<Option<u32>> {
            Ok(u32::try_from(read_uint(&mut bytes)?)
                .map_err(storage)?
                .checked_sub(1))
        };
        let (tx, event) = (part()?, part()?);
        out.push((Position { height, tx, event }, head & 1 == 1));
    }
    Ok(out)
}

pub struct Row {
    pub first: u64,
    last: u64,
    txs: u64,
    /// The transaction that `txs` counted last.
    counted: Option<(u64, u32)>,
    postings: Vec<u8>,
}

impl Row {
    pub fn encode(&self) -> Vec<u8> {
        let mut out = Vec::with_capacity(self.postings.len() + 2);
        push_uint(&mut out, self.txs);
        out.extend_from_slice(&self.postings);
        out
    }

    pub fn positions(&self) -> Result<Vec<(Position, bool)>> {
        decode_postings(self.first, &self.postings)
    }
}

/// Collects the rows of one run. Blocks must be added in height order.
#[derive(Default)]
pub struct Rows(pub HashMap<TermKey, Row>);

impl Rows {
    fn push(&mut self, term: TermKey, at: Position, indexed: bool) {
        let row = self.0.entry(term).or_insert_with(|| Row {
            first: at.height,
            last: at.height,
            txs: 0,
            counted: None,
            postings: Vec::new(),
        });
        push_uint(
            &mut row.postings,
            (at.height - row.last) << 1 | u64::from(indexed),
        );
        row.last = at.height;
        push_uint(&mut row.postings, at.tx.map_or(0, |i| u64::from(i) + 1));
        push_uint(&mut row.postings, at.event.map_or(0, |i| u64::from(i) + 1));
        // The postings of one transaction arrive together.
        let tx = at.tx.filter(|_| indexed).map(|tx| (at.height, tx));
        if tx.is_some() && row.counted != tx {
            row.txs += 1;
            row.counted = tx;
        }
    }

    pub fn add(&mut self, secret: &[u8], block: &BlockRecord) {
        self.add_events(secret, block.height, None, &block.block_events);
        for tx in &block.txs {
            self.add_events(secret, block.height, Some(tx.index), &tx.events);
        }
    }

    fn add_events(
        &mut self,
        secret: &[u8],
        height: u64,
        tx: Option<u32>,
        events: &[Event],
    ) {
        let mut present = Vec::new();
        for (i, event) in events.iter().enumerate() {
            present.push(Term::Kind(&event.kind).key(secret));
            // An event may repeat an attribute. It counts as indexed if any of
            // the repeats is.
            let mut terms: Vec<(TermKey, bool)> = Vec::new();
            for a in event.attributes.iter().filter(|a| !a.key.is_empty()) {
                let indexed = a.index && searchable(&event.kind, &a.key, tx);
                present.push(Term::Field(&event.kind, &a.key).key(secret));
                terms.push((
                    Term::Value(&event.kind, &a.key, &a.value).key(secret),
                    indexed,
                ));
                if let Some(text) = json_string(&a.value) {
                    if a.value != format!("\"{text}\"") {
                        terms.push((
                            Term::Json(&event.kind, &a.key, &text).key(secret),
                            indexed,
                        ));
                    }
                }
            }
            terms.sort_unstable_by(|a, b| b.cmp(a));
            terms.dedup_by_key(|t| t.0);
            for (term, indexed) in terms {
                self.push(
                    term,
                    Position {
                        height,
                        tx,
                        event: Some(i as u32),
                    },
                    indexed,
                );
            }
        }
        present.sort_unstable();
        present.dedup();
        for term in present {
            self.push(
                term,
                Position {
                    height,
                    tx,
                    event: None,
                },
                true,
            );
        }
    }
}

/// Go indexes only events with a type, and reserves the names that queries use
/// for the hash and the height.
pub fn searchable(kind: &str, key: &str, tx: Option<u32>) -> bool {
    let reserved = match tx {
        Some(_) => kind == "tx" && (key == "hash" || key == "height"),
        None => kind == "block" && key == "height",
    };
    !kind.is_empty() && !key.is_empty() && !reserved
}

/// The string a JSON string literal decodes to, or `None` for other values.
pub fn json_string(raw: &str) -> Option<String> {
    let raw = raw.trim();
    if !raw.starts_with('"') {
        return None;
    }
    serde_json::from_str(raw).ok()
}
