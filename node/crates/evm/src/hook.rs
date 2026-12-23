//! What a caller can watch while the EVM runs. Without a hook, `exec` runs as
//! if this file did not exist.

use crate::journal::Sdb;
use nibiru_node_types::Result;
use revm::handler::EthFrame;
use revm::interpreter::InstructionResult;
use revm::primitives::{Address, U256};

// Without a hook in the crate, nothing reads these yet.
#[allow(dead_code)]
/// The start of a call, a creation or a SELFDESTRUCT.
pub(crate) struct Enter<'a> {
    pub depth: usize,
    /// The opcode that names the kind. A transaction's own message is a CALL
    /// or a CREATE.
    pub kind: u8,
    pub from: Address,
    pub to: Address,
    pub input: &'a [u8],
    pub gas: u64,
    /// `None` for a STATICCALL.
    pub value: Option<U256>,
}

#[allow(dead_code)]
/// Its end.
pub(crate) struct Exit<'a> {
    pub depth: usize,
    pub output: &'a [u8],
    pub gas_used: u64,
    /// geth's text if it failed.
    pub error: Option<&'a str>,
    /// Whether it failed by REVERT, which keeps the output.
    pub reverted: bool,
}

/// An `Err` ends the run as a failure of the node.
pub(crate) trait Hook {
    /// A message starts: the transaction's own, or one that a precompile
    /// sends.
    fn tx_start(&mut self, _gas_limit: u64) {}
    /// Follows every `tx_start`. `None` if the message was refused.
    fn tx_end(&mut self, _gas_used: Option<u64>) {}
    fn enter(&mut self, _: Enter<'_>) {}
    fn exit(&mut self, _: Exit<'_>) {}

    /// Runs before each opcode of every frame. `refunds` is the transaction's
    /// refund counter. A hook that knows geth would fail this step before
    /// running it returns geth's text.
    fn before(
        &mut self,
        _: &EthFrame,
        _: &mut Sdb<'_>,
        _refunds: u64,
    ) -> Result<Option<String>> {
        Ok(None)
    }

    /// Runs after each opcode, with its result.
    fn after(
        &mut self,
        _: &EthFrame,
        _: &mut Sdb<'_>,
        _: std::result::Result<(), InstructionResult>,
    ) -> Result<()> {
        Ok(())
    }
}
