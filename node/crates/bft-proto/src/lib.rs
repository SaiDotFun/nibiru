//! Protobuf messages of the consensus engine, generated from `bft/proto`.
//!
//! Go marks many embedded messages `nullable = false` and always writes them,
//! even when empty. prost has no such option: those fields are `Option` here,
//! and code that must match Go byte for byte sets them to `Some`.
//!
//! Read messages with [`decode`], not with `Message::decode`.

mod decode;

#[allow(clippy::all)]
mod generated {
    include!(concat!(env!("OUT_DIR"), "/proto.rs"));
}

pub use decode::{decode, skip, varint, BytesValue};
pub use generated::tendermint::*;
pub use prost::{Message, Name};
pub use prost_types::{Duration, Timestamp};
