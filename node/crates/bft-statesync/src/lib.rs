//! State sync: restores the application from a snapshot that peers offer, as
//! `bft/statesync` does in Go. Speaks the same messages on the same channels.
//!
//! The application owns the snapshot format and checks each chunk. This crate
//! finds snapshots, fetches the chunks, and compares the result with a state
//! that a [`StateProvider`] verified.

mod chunks;
mod message;
mod pool;
mod sync;

pub use message::{CHUNK_CHANNEL, SNAPSHOT_CHANNEL};
pub use sync::*;
