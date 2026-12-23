//! Decodes Nibiru transactions as the Go node does: Cosmos transactions with
//! their sign bytes (direct, amino JSON, EIP-712) and Ethereum transactions
//! with sender recovery.

mod error;
mod types;

pub use error::{Result, TxError};
pub use types::*;
