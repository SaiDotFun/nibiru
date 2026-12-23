//! x-bank: balances, supply, denom metadata and 18-decimal NIBI.
//!
//! The contract keeps the rules of Nibiru's Go module `x/bank`, and stores
//! balances, supply, metadata and wei remainders under the same raw keys and
//! values. See [`state`] for the layout.
//!
//! - [`msg::SudoMsg`] holds the host-only operations. The host has already
//!   checked signatures, and it knows which coins a vesting account has
//!   locked, so every spend by an ordinary account arrives this way.
//! - [`msg::ExecuteMsg`] serves other contracts: named minters, and the
//!   authority that sets send restrictions.
//!
//! Events carry the names, attributes and order of the Go module. The host
//! publishes them without the `wasm-` prefix, and creates the account of a
//! first-time recipient, because accounts are host state.

pub mod contract;
pub mod error;
pub mod ledger;
pub mod msg;
pub mod query;
pub mod state;

#[cfg(test)]
mod tests;
#[cfg(test)]
// mod vectors_test;
