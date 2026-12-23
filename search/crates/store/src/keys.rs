//! Key layout. Integers in keys are big-endian, so byte order is chain order.
//!
//! | Table      | Key                                       | Value               |
//! |------------|-------------------------------------------|---------------------|
//! | Meta       | name                                      | varies              |
//! | Field      | hash of an attribute key, of an event type| the event type      |
//! | Block      | height                                    | block head          |
//! | TxCount    | height, only for blocks with transactions | u32                 |
//! | Tx         | height, tx index                          | transaction         |
//! | Hash       | transaction hash                          | height, tx index    |
//! | Superseded | height, tx index                          | empty               |
//! | Posting    | term, first height                        | see `posting`       |
//! | Run        | first height                              | empty               |

use nibiru_search_types::Result;
use sha2::{Digest, Sha256};

use crate::engine::storage;

/// Postings of a term are split at multiples of this many heights.
pub const WINDOW: u64 = 1024;
/// Posting keys store heights in 48 bits.
pub const MAX_HEIGHT: u64 = (1 << 48) - 1;

/// Something a posting list exists for.
#[derive(Clone, Copy)]
pub enum Term<'a> {
    /// Events whose attribute has this raw value.
    Value(&'a str, &'a str, &'a str),
    /// Events whose attribute is an unusual JSON encoding of this string.
    Json(&'a str, &'a str, &'a str),
    /// Transactions and blocks with an event of this type and attribute key.
    Field(&'a str, &'a str),
    /// Transactions and blocks with an event of this type.
    Kind(&'a str),
}

/// Eighty bits of a hash that is keyed with a random number per store, so
/// nobody can search for two values that share a term. With ten billion terms,
/// a query hits a foreign term with a chance of one in 10^14.
pub type TermKey = [u8; 10];

impl Term<'_> {
    pub fn key(self, secret: &[u8]) -> TermKey {
        let (tag, parts) = match self {
            Term::Value(kind, key, value) => (0, [kind, key, value]),
            Term::Json(kind, key, value) => (1, [kind, key, value]),
            Term::Field(kind, key) => (2, [kind, key, ""]),
            Term::Kind(kind) => (3, [kind, "", ""]),
        };
        let mut hash = Sha256::new_with_prefix(secret);
        hash.update([tag]);
        for part in parts {
            hash.update((part.len() as u64).to_be_bytes());
            hash.update(part);
        }
        hash.finalize()[..10]
            .try_into()
            .expect("a SHA-256 hash is longer than ten bytes")
    }
}

/// Prefix of every event type that has this attribute key.
pub fn fields_of(key: &str) -> Vec<u8> {
    Sha256::digest(key)[..16].to_vec()
}

pub fn field(key: &str, kind: &str) -> Vec<u8> {
    [fields_of(key), Sha256::digest(kind)[..16].to_vec()].concat()
}

pub fn tx(height: u64, index: u32) -> Vec<u8> {
    [&height.to_be_bytes()[..], &index.to_be_bytes()].concat()
}

pub fn posting(term: &TermKey, height: u64) -> Vec<u8> {
    [&term[..], &height.to_be_bytes()[2..]].concat()
}

/// The first height of a posting row, from its key.
pub fn posting_height(key: &[u8]) -> Result<u64> {
    let mut height = [0; 8];
    height[2..].copy_from_slice(
        key.get(10..16).ok_or_else(|| storage("bad posting key"))?,
    );
    Ok(u64::from_be_bytes(height))
}

pub fn be32(bytes: &[u8]) -> Result<u32> {
    Ok(u32::from_be_bytes(bytes.try_into().map_err(storage)?))
}

pub fn be64(bytes: &[u8]) -> Result<u64> {
    Ok(u64::from_be_bytes(bytes.try_into().map_err(storage)?))
}
