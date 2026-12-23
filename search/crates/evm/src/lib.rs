//! Ethereum receipts and logs for the search service.
//!
//! [`EvmIndex`] is filled from the same [`BlockRecord`]s as the transaction
//! index but lives in its own directory with its own coverage, so it can be
//! rebuilt alone. [`rpc::call`] answers `eth_getLogs`,
//! `eth_getTransactionReceipt` and `eth_getBlockReceipts` from it.
//!
//! [`BlockRecord`]: nibiru_search_types::BlockRecord

mod block;
mod bloom;
mod index;
pub mod rpc;
mod tx;

pub use block::{EvmBlock, Log, Receipt};
pub use bloom::Bloom;
pub use index::{BlockId, EvmIndex, Filter, Limits};
pub use tx::{decode, eth_chain_id, Address, EthTx, Hash, Kind};
