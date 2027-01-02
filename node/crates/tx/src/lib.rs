//! Decodes Nibiru transactions as the Go node does: Cosmos transactions with
//! their sign bytes, and Ethereum transactions with sender recovery.
//!
//! Go hides EIP-712 signing behind a codec that the node never sets, so such
//! signatures do not verify there, and this crate does not build their payload.

mod address;
mod amino;
mod decode;
mod error;
mod eth;
mod json;
mod json_error;
mod message;
mod number;
mod schema;
mod types;
mod wire;

#[cfg(test)]
mod vectors_test;

pub use address::{checksummed, from_bech32, parse_bech32, to_bech32};
pub use decode::{canonical, decode, message_signers};
pub use error::{Result, TxError};
pub use json_error::syntax_error;
pub use types::*;
