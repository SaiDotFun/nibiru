//! Protobuf messages of the consensus engine, generated from `bft/proto`.
//!
//! Go marks many embedded messages `nullable = false` and always writes them,
//! even when empty. prost has no such option: those fields are `Option` here,
//! and code that must match Go byte for byte sets them to `Some`.

pub mod evidence;

#[allow(clippy::all)]
mod generated {
    include!(concat!(env!("OUT_DIR"), "/proto.rs"));
}

pub use generated::tendermint::*;
pub use prost::Message;
pub use prost_types::{Duration, Timestamp};
