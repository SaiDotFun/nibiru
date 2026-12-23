//! On-disk encoding of search records, and arithmetic on covered heights.
//!
//! Store a block as one head row ([`encode_head`]) and one row for each
//! transaction ([`encode_tx`]), so a transaction loads without its block.
//! [`encode_block`] joins the same bytes into one value for files and tests.
//!
//! Decoders accept arbitrary bytes and return an error instead of panicking.
//! Their memory is proportional to the row, after expanding it to 64 MiB at
//! most if it is compressed.

mod coverage;
mod pack;
mod record;
mod wire;

pub use coverage::{gaps, require, Coverage, Link, Range};
pub use record::{
    decode_block, decode_head, decode_tx, encode_block, encode_head, encode_tx, BlockHead,
};
pub use wire::DecodeError;
