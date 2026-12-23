//! What geth charges for one opcode, worked out before it runs.
//!
//! Traces show this price also for a step that then fails, where revm stops
//! early. The rules are those of `core/vm/gas_table.go` and
//! `operations_acl.go` in our geth fork, for Shanghai.

use crate::exec::SPEC;
use crate::failure::{
    is_call, is_later, memory_op, Step, COLD_SURCHARGE, MAX_INITCODE, MAX_MEMORY,
};
use crate::journal::Sdb;
use nibiru_node_types::Result;
use revm::bytecode::opcode::{self as op, OpCode};
use revm::context_interface::cfg::GasParams;
use revm::context_interface::context::SStoreResult;
use revm::handler::EthFrame;
use revm::interpreter::instructions::{gas_table_spec, GasTable};
use revm::interpreter::interpreter_types::Jumps;
use revm::interpreter::InstructionResult;
use revm::primitives::{Address, U256};

const COLD_SLOT: u64 = 2_100;
const WARM_READ: u64 = 100;
const COLD_ACCOUNT: u64 = 2_600;
const NEW_ACCOUNT: u64 = 25_000;
const VALUE_TRANSFER: u64 = 9_000;
/// SSTORE needs more than this.
const SENTRY: u64 = 2_300;

pub(crate) struct Prices {
    constant: GasTable,
    params: GasParams,
}

pub(crate) struct Price {
    pub cost: u64,
    /// Change to the refund counter.
    pub refund: i64,
    /// geth's text if the step fails before it runs.
    pub failure: Option<String>,
}

/// geth found an error while working out the price, which it then leaves out.
struct Unpriced;

impl Prices {
    pub fn new() -> Self {
        Self {
            constant: gas_table_spec(SPEC),
            params: GasParams::new_spec(SPEC),
        }
    }

    pub fn of(&self, frame: &EthFrame, sdb: &Sdb<'_>) -> Result<Price> {
        let i = &frame.interpreter;
        let (code, gas) = (i.bytecode.opcode(), i.gas.remaining());
        let height = i.stack.len();
        let constant = self.constant_of(code);
        let failed = |cost, refund| {
            let mut step = Step::default();
            step.record(frame, sdb);
            Price {
                cost,
                refund,
                failure: Some(step.explain(InstructionResult::OutOfGas)),
            }
        };
        let (needs, leaves) = match OpCode::new(code) {
            Some(o) if !is_later(code) => {
                (usize::from(o.inputs()), usize::from(o.outputs()))
            }
            _ => (0, 0),
        };
        if height < needs || height > 1_024 + needs - leaves || gas < constant {
            return Ok(failed(constant, 0));
        }
        match self.dynamic(frame, sdb, gas - constant)? {
            Err(Unpriced) => Ok(failed(constant, 0)),
            Ok((dynamic, refund)) => {
                let cost = constant.wrapping_add(dynamic);
                Ok(if gas - constant < dynamic {
                    failed(cost, refund)
                } else {
                    Price {
                        cost,
                        refund,
                        failure: None,
                    }
                })
            }
        }
    }

    /// geth's `constantGas`. revm splits some prices in another way.
    fn constant_of(&self, code: u8) -> u64 {
        if let Some((constant, _)) = memory_op(code) {
            return constant;
        }
        match code {
            op::EXP | op::SLOAD | op::SSTORE => 0,
            op::BALANCE | op::EXTCODESIZE | op::EXTCODEHASH => WARM_READ,
            op::SELFDESTRUCT => 5_000,
            _ if is_later(code) || OpCode::new(code).is_none() => 0,
            _ => self.constant[usize::from(code)].into(),
        }
    }

    /// geth's `dynamicGas` and what it adds to the refund counter. `gas` is
    /// what the constant part left. The stack holds every operand.
    fn dynamic(
        &self,
        frame: &EthFrame,
        sdb: &Sdb<'_>,
        gas: u64,
    ) -> Result<std::result::Result<(u64, i64), Unpriced>> {
        let i = &frame.interpreter;
        let code = i.bytecode.opcode();
        let this = i.input.target_address;
        let stack = i.stack.data();
        let arg = |n: usize| stack[stack.len() - 1 - n];
        let address = |n| Address::from_word(arg(n).into());
        let cold = |a| !sdb.is_warm(a);
        let plain = |gas| Ok(Ok((gas, 0)));

        if memory_op(code).is_some() {
            let mut step = Step::default();
            step.record(frame, sdb);
            return self.memory(&step, code, sdb, gas);
        }
        match code {
            op::EXP => plain(10 + 50 * arg(1).bit_len().div_ceil(8) as u64),
            op::BALANCE | op::EXTCODESIZE | op::EXTCODEHASH => {
                plain(if cold(address(0)) { COLD_SURCHARGE } else { 0 })
            }
            op::SLOAD => plain(if sdb.slot_is_cold(this, arg(0)) {
                COLD_SLOT
            } else {
                WARM_READ
            }),
            op::SSTORE => {
                if gas <= SENTRY {
                    return Ok(Err(Unpriced));
                }
                let (original_value, present_value) = sdb.slot(this, arg(0))?;
                let values = SStoreResult {
                    original_value,
                    present_value,
                    new_value: arg(1),
                };
                let cold = sdb.slot_is_cold(this, arg(0));
                Ok(Ok((
                    self.params.sstore_static_gas()
                        + self.params.sstore_dynamic_gas(true, &values, cold),
                    self.params.sstore_refund(true, &values),
                )))
            }
            op::SELFDESTRUCT => {
                let to = address(0);
                let mut price = if cold(to) { COLD_ACCOUNT } else { 0 };
                if sdb.is_empty(to)? && !sdb.balance(this)?.is_zero() {
                    price += NEW_ACCOUNT;
                }
                plain(price)
            }
            _ => plain(0),
        }
    }

    fn memory(
        &self,
        step: &Step,
        code: u8,
        sdb: &Sdb<'_>,
        mut gas: u64,
    ) -> Result<std::result::Result<(u64, i64), Unpriced>> {
        let Some(size) = step.memory_size().filter(|s| *s <= MAX_MEMORY) else {
            return Ok(Err(Unpriced));
        };
        let old = step.memory();
        let expand = if size > old {
            memory_price(size) - memory_price(old)
        } else {
            0
        };
        // Lengths fit, or `memory_size` would have failed.
        let words = |i| step.arg(i).saturating_to::<u64>().div_ceil(32);
        let address = || Address::from_word(step.arg(1).into());
        let mut price = expand;
        match code {
            op::KECCAK256 => price += 6 * words(1),
            op::CALLDATACOPY | op::CODECOPY | op::RETURNDATACOPY => {
                price += 3 * words(2)
            }
            op::EXTCODECOPY => {
                price += 3 * words(3);
                if !sdb.is_warm(Address::from_word(step.arg(0).into())) {
                    price += COLD_SURCHARGE;
                }
            }
            op::LOG0..=op::LOG4 => {
                price += 375 * (1 + u64::from(code - op::LOG0))
                    + 8 * step.arg(1).saturating_to::<u64>()
            }
            op::CREATE | op::CREATE2 => {
                if step.arg(2) > U256::from(MAX_INITCODE) {
                    return Ok(Err(Unpriced));
                }
                let per_word = if code == op::CREATE { 2 } else { 8 };
                price += per_word * words(2);
            }
            _ if is_call(code) => {
                let mut surcharge = 0;
                if !sdb.is_warm(address()) {
                    let Some(left) = gas.checked_sub(COLD_SURCHARGE) else {
                        return Ok(Err(Unpriced));
                    };
                    (gas, surcharge) = (left, COLD_SURCHARGE);
                }
                let has_value = matches!(code, op::CALL | op::CALLCODE)
                    && !step.arg(2).is_zero();
                if has_value {
                    price += VALUE_TRANSFER;
                    if code == op::CALL && sdb.is_empty(address())? {
                        price += NEW_ACCOUNT;
                    }
                }
                // Go's subtraction wraps when the gas does not cover the call.
                let left = gas.wrapping_sub(price);
                let most = left - left / 64;
                let sent = u64::try_from(step.arg(0))
                    .map_or(most, |asked| asked.min(most));
                let Some(sum) = price
                    .checked_add(sent)
                    .and_then(|p| p.checked_add(surcharge))
                else {
                    return Ok(Err(Unpriced));
                };
                price = sum;
            }
            _ => {}
        }
        Ok(Ok((price, 0)))
    }
}

fn memory_price(bytes: u64) -> u64 {
    let words = bytes.div_ceil(32);
    words * 3 + words * words / 512
}
