//! Store gas of single opcodes, for Cosmos messages that pay for the store
//! work of their EVM calls. `Sdb` and `exec` charge for calls and creations.
//!
//! geth works out the price of some opcodes from state, and those reads come
//! before the opcode's own gas is taken. The others belong to its execution,
//! so a step that fails does not make them.

use crate::failure::Step;
use crate::hook::Hook;
use crate::journal::{Read, Sdb};
use crate::layout;
use nibiru_node_store::store_key;
use nibiru_node_types::{KvRead, Result};
use revm::bytecode::opcode as op;
use revm::context_interface::JournalTr;
use revm::handler::EthFrame;
use revm::interpreter::interpreter_types::{InputsTr, Jumps, RuntimeFlag};
use revm::interpreter::InstructionResult;
use revm::primitives::{Address, U256};

const SSTORE_SENTRY: u64 = 2_300;
const COLD_ACCOUNT: u64 = 2_600;
const SELFDESTRUCT: u64 = 5_000;
const NEW_ACCOUNT: u64 = 25_000;

/// What the current opcode reads if it succeeds.
pub(crate) struct Tolls {
    height: u64,
    then: Option<Then>,
}

impl Tolls {
    pub fn new(height: u64) -> Self {
        Self { height, then: None }
    }
}

enum Then {
    Read(Read),
    /// The hash is only looked up for an account that is not empty.
    CodeHash(Address),
    /// The contract, the slot, and its value before the opcode.
    Store(Address, U256, U256, U256),
    BlockHash(U256),
}

impl Hook for Tolls {
    fn before(
        &mut self,
        frame: &EthFrame,
        sdb: &mut Sdb<'_>,
        _: u64,
    ) -> Result<Option<String>> {
        self.then = None;
        let i = &frame.interpreter;
        let (stack, gas) = (i.stack.data(), i.gas.remaining());
        let arg = |n: usize| stack.len().checked_sub(n + 1).map(|at| stack[at]);
        let this = i.input.target_address();
        let code = i.bytecode.opcode();
        self.then = match (code, arg(0), arg(1)) {
            (op::BALANCE, Some(a), _) => {
                Some(Then::Read(Read::Balance(addr(a))))
            }
            (op::SELFBALANCE, ..) => Some(Then::Read(Read::Balance(this))),
            (op::EXTCODESIZE, Some(a), _) => {
                Some(Then::Read(Read::CodeSize(addr(a))))
            }
            (op::EXTCODECOPY, Some(a), _) => {
                Some(Then::Read(Read::Code(addr(a))))
            }
            (op::EXTCODEHASH, Some(a), _) => Some(Then::CodeHash(addr(a))),
            (op::SLOAD, Some(slot), _) => {
                // As Go with its default settings.
                sdb.charge(&[Read::State(this, slot)])?;
                Some(Then::Read(Read::State(this, slot)))
            }
            (op::BLOCKHASH, Some(height), _) => Some(Then::BlockHash(height)),
            (op::SSTORE, Some(slot), Some(value)) if gas > SSTORE_SENTRY => {
                sdb.charge(&[Read::State(this, slot)])?;
                let old = layout::load_slot(&sdb.store, &this, slot)?;
                if old != value {
                    sdb.charge(&[Read::CommittedState(this, slot)])?;
                }
                Some(Then::Store(this, slot, old, value))
            }
            (op::CALL, Some(_), Some(to)) => {
                let value = arg(2).is_some_and(|v| !v.is_zero());
                let mut step = Step::default();
                step.record(frame, sdb);
                if value && step.reaches_call_price() {
                    sdb.charge(&[Read::Account(addr(to))])?;
                }
                None
            }
            (op::SELFDESTRUCT, Some(to), _) if gas >= SELFDESTRUCT => {
                let fixed = i.runtime_flag.is_static();
                destroy(sdb, this, addr(to), gas - SELFDESTRUCT, fixed)?;
                None
            }
            _ => None,
        };
        Ok(None)
    }

    fn after(
        &mut self,
        _: &EthFrame,
        sdb: &mut Sdb<'_>,
        result: std::result::Result<(), InstructionResult>,
    ) -> Result<()> {
        let (Some(then), Ok(())) = (self.then.take(), result) else {
            return Ok(());
        };
        match then {
            Then::Read(read) => sdb.charge(&[read]),
            Then::CodeHash(addr) => {
                sdb.charge(&[Read::Account(addr)])?;
                if sdb.is_empty(addr)? {
                    return Ok(());
                }
                sdb.charge(&[Read::Account(addr)])
            }
            Then::Store(this, slot, old, new) => {
                let key = layout::slot_key(&this, slot);
                let old =
                    (!old.is_zero()).then(|| old.to_be_bytes::<32>().to_vec());
                sdb.charge_as_if(&key, old, |kv, key| {
                    kv.get(key)?;
                    // Go looks for a record before it deletes one.
                    if new.is_zero() && !kv.has(key)? {
                        return Ok(());
                    }
                    layout::store_slot(kv, &this, slot, new)
                })
            }
            Then::BlockHash(height) => {
                let now = self.height;
                let asked = u64::try_from(height).unwrap_or(u64::MAX);
                if asked >= now || asked < now.saturating_sub(256) {
                    return Ok(());
                }
                let key = format!("P{asked}");
                sdb.paid(|kv| kv.get(&store_key("staking", key.as_bytes())))
                    .map(drop)
            }
        }
    }
}

fn addr(word: U256) -> Address {
    Address::from_word(word.into())
}

/// SELFDESTRUCT, with `gas` left after its constant price. The opcode moves
/// the balance in one step, so its charges come from a trial run.
fn destroy(
    sdb: &mut Sdb<'_>,
    this: Address,
    to: Address,
    gas: u64,
    is_static: bool,
) -> Result<()> {
    let mut price = if sdb.is_warm(to) { 0 } else { COLD_ACCOUNT };
    sdb.charge(&[Read::Account(to)])?;
    let value = sdb.balance(this)?;
    if sdb.is_empty(to)? {
        sdb.charge(&[Read::Balance(this)])?;
        if !value.is_zero() {
            price += NEW_ACCOUNT;
        }
    }
    if gas < price || is_static {
        return Ok(());
    }
    // Go takes no snapshot here, so the level stays the same.
    let (level, start) = (sdb.level, sdb.checkpoint());
    sdb.level = level;
    sdb.charge(&[Read::Balance(this)])?;
    sdb.add_balance(to, value)?;
    // Counts if the gas runs out from here on.
    sdb.mark_destroyed(this);
    sdb.charge(&[Read::Balance(this)])?;
    let left = sdb.balance(this)?;
    sdb.sub_balance(this, left)?;
    sdb.checkpoint_revert(start);
    sdb.level = level;
    Ok(())
}
