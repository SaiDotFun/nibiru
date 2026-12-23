//! State commitment: an LtHash summary per store, and the app hash over them.
//!
//! Matches the Go package `lib/cosmos-sdk/store/flat/lthash` and the Go
//! `CommitInfo.Hash`, checked against vectors from both.

mod app_hash;
mod lthash;

pub use app_hash::app_hash;
pub use lthash::{Builder, Change, OutOfOrder, Summary, SIZE};
