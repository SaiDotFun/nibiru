//! Ethereum receipts and logs for the search service.
//!
//! [`EvmIndex`] is filled from the same [`BlockRecord`]s as the transaction
//! index but lives in its own directory with its own coverage, so it can be
//! rebuilt alone. [`rpc::write`] answers the methods in [`rpc::METHODS`] from it
//! as JSON text, and [`rpc::call`] as a value.
//!
//! [`BlockRecord`]: nibiru_search_types::BlockRecord

mod block;
mod bloom;
mod index;
pub mod rpc;
mod tx;

pub use block::{EvmBlock, Log, Receipt};
pub use bloom::Bloom;
pub use index::{BlockId, EvmIndex, Filter, Limits, ReceiptAndLogs};
pub use tx::{decode, eth_chain_id, Address, EthTx, Hash, Kind};
