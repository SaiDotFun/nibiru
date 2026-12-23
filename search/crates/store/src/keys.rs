//! Key layout. Every integer is big-endian, so byte order is chain order.
//!
//! | Table      | Key                                          | Value               |
//! |------------|----------------------------------------------|---------------------|
//! | Meta       | name                                         | varies              |
//! | Field      | term(attribute key), term(event type)        | field id            |
//! | Link       | height                                       | hash, parent hash   |
//! | Block      | height                                       | block without txs   |
//! | TxCount    | height, only for blocks with transactions    | u32                 |
//! | Tx         | height, tx index                             | transaction         |
//! | Hash       | transaction hash                             | its inclusions      |
//! | Superseded | height, tx index                             | empty               |
//! | Exact      | field id, value term, position               | flag                |
//! | Scan       | field id, position, attribute number         | flag, value         |
//!
//! A field is one (event type, attribute key) pair. Numbering the pairs keeps
//! their long names out of the two large tables. The field with an empty
//! attribute key lists the events of a type.

use nibiru_search_types::{Position, Result};
use sha2::{Digest, Sha256};

use crate::engine::storage;

/// Values up to this length are stored as they are, longer ones as a hash.
const INLINE: usize = 32;
const HASHED: u8 = 0xff;
/// Separates decoded JSON strings from raw values in `Table::Exact`.
const JSON: u8 = 0xfe;

pub const POSITION: usize = 16;

/// A term is never a prefix of another term.
fn push_term(key: &mut Vec<u8>, text: &str) {
    if text.len() <= INLINE {
        key.push(text.len() as u8);
        key.extend_from_slice(text.as_bytes());
    } else {
        key.push(HASHED);
        key.extend_from_slice(&Sha256::digest(text));
    }
}

pub fn field(key: &str, kind: &str) -> Vec<u8> {
    let mut out = fields_of(key);
    push_term(&mut out, kind);
    out
}

/// Prefix of every field with this attribute key.
pub fn fields_of(key: &str) -> Vec<u8> {
    let mut out = Vec::with_capacity(2 * (INLINE + 1));
    push_term(&mut out, key);
    out
}

pub fn tx(height: u64, index: u32) -> Vec<u8> {
    let mut out = height.to_be_bytes().to_vec();
    out.extend_from_slice(&index.to_be_bytes());
    out
}

pub fn exact(field: u32, value: &str) -> Vec<u8> {
    let mut out = Vec::with_capacity(4 + 1 + INLINE + POSITION);
    out.extend_from_slice(&field.to_be_bytes());
    push_term(&mut out, value);
    out
}

pub fn json(field: u32, decoded: &str) -> Vec<u8> {
    let mut out = field.to_be_bytes().to_vec();
    out.push(JSON);
    push_term(&mut out, decoded);
    out
}

/// `event` must be set: only events are indexed.
pub fn with_position(mut prefix: Vec<u8>, height: u64, tx: Option<u32>, event: u32) -> Vec<u8> {
    prefix.extend_from_slice(&height.to_be_bytes());
    prefix.extend_from_slice(&tx.map_or(0, |i| i + 1).to_be_bytes());
    prefix.extend_from_slice(&event.to_be_bytes());
    prefix
}

/// Reads the position that follows a prefix of `at` bytes.
pub fn position(key: &[u8], at: usize) -> Result<Position> {
    let bytes = key.get(at..at + POSITION).ok_or_else(|| storage("index key is too short"))?;
    let tx = be32(&bytes[8..12])?;
    Ok(Position {
        height: be64(&bytes[..8])?,
        tx: tx.checked_sub(1),
        event: Some(be32(&bytes[12..])?),
    })
}

/// First and last possible keys under `prefix` for an inclusive height range.
pub fn height_bounds(prefix: &[u8], heights: (u64, u64)) -> (Vec<u8>, Vec<u8>) {
    let mut first = prefix.to_vec();
    first.extend_from_slice(&heights.0.to_be_bytes());
    let mut last = prefix.to_vec();
    last.extend_from_slice(&heights.1.to_be_bytes());
    // The longest suffix after a height is tx, event and attribute number.
    last.extend_from_slice(&[0xff; 12]);
    (first, last)
}

pub fn be32(bytes: &[u8]) -> Result<u32> {
    Ok(u32::from_be_bytes(bytes.try_into().map_err(storage)?))
}

pub fn be64(bytes: &[u8]) -> Result<u64> {
    Ok(u64::from_be_bytes(bytes.try_into().map_err(storage)?))
}
