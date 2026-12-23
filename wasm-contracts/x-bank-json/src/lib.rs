//! x-bank with its records stored as typed JSON.
//!
//! The logic is `x-bank`'s own source, so the two contracts can only differ
//! in [`state`]. `COMPARISON.md` compares them. When one design is chosen,
//! the other crate goes away.

pub mod contract;
#[path = "../../x-bank/src/error.rs"]
pub mod error;
#[path = "../../x-bank/src/ledger.rs"]
pub mod ledger;
#[path = "../../x-bank/src/msg.rs"]
pub mod msg;
pub mod query;
pub mod state;


#[cfg(test)]
mod tests;
#[cfg(test)]
mod vectors_test;
