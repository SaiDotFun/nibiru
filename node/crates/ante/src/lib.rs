//! Admission checks that run before a transaction's messages: accounts,
//! signatures, fees and nonces. The order of the checks is that of
//! `app/ante.go` and `evm/evmante/all_evmante.go`, because the first failure
//! decides the result code and the gas used.

mod contract_json;
mod cosmos;
mod evm;
mod keys;
mod mempool;
mod sudo;

use nibiru_node_fees::{bech32_address, sdk, MinGasPrice, Result, TxGas};
use nibiru_node_types::{BlockCtx, Event};

pub use contract_json::validate_contract_json;
pub use cosmos::check_cosmos_tx;
pub use evm::{check_evm_tx, eth_chain_id, intrinsic_gas};
pub use keys::{address, verify_single};
pub use mempool::{EvmMempool, TxKey, MAX_PENDING_TXS_PER_SENDER};
pub use sudo::{sudo_contract, zero_gas_actors};

/// Why a transaction is being checked.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Mode {
    /// First admission to the mempool.
    Check,
    /// Another look at a mempool transaction after a block.
    Recheck,
    /// Gas estimation: signatures may be missing.
    Simulate,
    /// Execution in a block.
    Deliver,
}

/// What the checks need besides the transaction and the state.
pub struct AnteCtx<'a> {
    pub block: &'a BlockCtx,
    pub mode: Mode,
    /// The transaction as received.
    pub tx_bytes: &'a [u8],
    /// `block.max_gas` of the consensus parameters; -1 is no limit.
    pub block_max_gas: i64,
    /// Height of the last committed block, for checks outside a block.
    pub last_committed_height: u64,
    /// The operator's prices, used outside blocks.
    pub min_gas_prices: &'a [MinGasPrice],
}

impl AnteCtx<'_> {
    /// The gas limit of one block, as `eth.BlockGasLimit` derives it.
    fn block_gas_limit(&self) -> u64 {
        match self.block_max_gas {
            max if max > 0 => max as u64,
            -1 => u64::MAX,
            _ if self.mode == Mode::Deliver => u64::MAX,
            _ => 0,
        }
    }
}

/// The checks' verdict. `gas` holds the wanted and used gas to report, also
/// after a failure. After an error the caller discards the store writes.
#[derive(Debug)]
pub struct Outcome {
    pub gas: TxGas,
    pub result: Result<Admitted>,
}

/// An accepted transaction. Execution continues on `Outcome::gas`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Admitted {
    pub priority: i64,
    pub events: Vec<Event>,
    /// The transaction pays nothing, so it gets no refund either.
    pub zero_gas: bool,
    /// Position among the block's Cosmos transactions, which contracts see.
    pub tx_counter: u32,
}

/// Accounts frozen on mainnet by the v2.18.1 release.
const QUARANTINED: [[u8; 20]; 1] = [[
    0x94, 0x7B, 0xE8, 0xCE, 0x20, 0xF2, 0xB6, 0xDE, 0xFC, 0x3E, 0xD8, 0x59,
    0x3A, 0xAE, 0xBF, 0x5E, 0x99, 0x74, 0x84, 0x1B,
]];

fn reject_quarantined(block: &BlockCtx, address: &[u8]) -> Result<()> {
    if block.chain_id == "cataclysm-1"
        && QUARANTINED.iter().any(|q| q == address)
    {
        let address = bech32_address(address);
        return Err(sdk::unauthorized(format!(
            "account {address} is quarantined"
        )));
    }
    Ok(())
}

#[cfg(test)]
mod vectors_test;
