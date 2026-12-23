//! Consensus data types, byte for byte equal to `bft/types`,
//! `bft/crypto/merkle` and `bft/state.State`.
//!
//! `TryFrom<pb::X>` decodes and validates what a peer sent. `From<&X>` encodes.
//! Go's nil byte slice is an empty [`Bytes`] here.

mod bits;
mod block;
mod commit;
mod error;
mod evidence;
pub mod merkle;
mod params;
mod part_set;
mod state;
mod time;
mod validator;
mod verify;
mod vote;

pub use bits::BitArray;
pub use block::*;
pub use bytes::Bytes;
pub use commit::*;
pub use error::{Error, Result};
pub use evidence::*;
pub use nibiru_bft_crypto::PublicKey;
pub use nibiru_bft_proto as proto;
pub use params::*;
pub use part_set::*;
pub use state::*;
pub use time::Time;
pub use validator::*;
pub use verify::Fraction;
pub use vote::*;

/// 20 bytes once validated. Empty in an absent commit signature.
pub type Address = Bytes;
/// Empty or 32 bytes, except the app hash, which the application chooses.
pub type Hash = Bytes;

#[cfg(test)]
mod vectors_test;
