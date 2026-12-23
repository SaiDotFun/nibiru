//! geth's text for a failed message. It is part of the transaction result, so
//! it must match to the byte.
//!
//! geth checks an opcode in a fixed order: defined, stack height, constant
//! gas, memory size, dynamic gas, and only then its own rules. revm orders
//! these checks per opcode, so a step that breaks two rules may report the
//! other one. `Step` keeps what geth would have looked at.

use crate::journal::Sdb;
use crate::step_cost::Prices;
use nibiru_node_types::Result;
use revm::bytecode::opcode::{self as op, OpCode};
use revm::handler::EthFrame;
use revm::interpreter::interpreter_types::{Jumps, RuntimeFlag};
use revm::interpreter::InstructionResult as R;
use revm::primitives::{Address, U256};

const OUT_OF_GAS: &str = "out of gas";
const OVERFLOW: &str = "gas uint64 overflow";
pub(crate) const MAX_INITCODE: u64 = 49_152;
pub(crate) const COLD_SURCHARGE: u64 = 2_500;
/// The most memory geth prices without overflowing.
pub(crate) const MAX_MEMORY: u64 = 0x1F_FFFF_FFE0;

/// The outermost frame just before its current opcode.
#[derive(Default)]
pub(crate) struct Step {
    code: u8,
    height: usize,
    gas: u64,
    memory: usize,
    /// Operands, top of the stack first. Only for opcodes that touch memory.
    args: [U256; 7],
    /// Whether a call's target had not been touched yet.
    cold: bool,
}

impl Step {
    #[inline]
    pub fn record(&mut self, frame: &EthFrame, sdb: &Sdb<'_>) {
        let i = &frame.interpreter;
        self.code = i.bytecode.opcode();
        self.height = i.stack.len();
        self.gas = i.gas.remaining();
        let Some((_, args)) = memory_op(self.code) else {
            return;
        };
        self.memory = i.memory.len();
        let stack = i.stack.data();
        for (slot, value) in self.args[..args].iter_mut().zip(stack.iter().rev())
        {
            *slot = *value;
        }
        if is_call(self.code) && self.height > 1 {
            self.cold = !sdb.is_warm(Address::from_word(self.args[1].into()));
        }
    }

    /// Why this step halted the frame.
    pub fn explain(&self, result: R) -> String {
        let opcode = match OpCode::new(self.code) {
            Some(o) if !is_later(self.code) => o,
            _ => return undefined(self.code),
        };
        let (needs, leaves) =
            (usize::from(opcode.inputs()), usize::from(opcode.outputs()));
        if self.height < needs {
            return format!("stack underflow ({} <=> {needs})", self.height);
        }
        let limit = 1_024 + needs - leaves;
        if self.height > limit {
            return format!("stack limit reached {} ({limit})", self.height);
        }
        if let Some((constant, _)) = memory_op(self.code) {
            if let Some(text) = self.memory_failure(constant) {
                return text;
            }
        }
        if self.code == op::SSTORE && self.gas <= 2_300 {
            return format!(
                "{OUT_OF_GAS}: not enough gas for reentrancy sentry"
            );
        }
        match result {
            R::InvalidJump => "invalid jump destination",
            R::OutOfOffset => "return data out of bounds",
            R::StateChangeDuringStaticCall | R::CallNotAllowedInsideStatic => {
                "write protection"
            }
            _ => OUT_OF_GAS,
        }
        .into()
    }

    /// Whether geth gets as far as asking if the target of this CALL is empty.
    pub fn reaches_call_price(&self) -> bool {
        let cold = if self.cold { COLD_SURCHARGE } else { 0 };
        self.height >= 7
            && self.gas >= 100 + cold
            && self.memory_size().is_some()
    }

    fn memory_failure(&self, constant: u64) -> Option<String> {
        let Some(gas) = self.gas.checked_sub(constant) else {
            return Some(OUT_OF_GAS.into());
        };
        let Some(size) = self.memory_size() else {
            return Some(OVERFLOW.into());
        };
        if is_call(self.code) && self.cold && gas < COLD_SURCHARGE {
            return Some(format!("{OUT_OF_GAS}: {OUT_OF_GAS}"));
        }
        if size > MAX_MEMORY {
            return Some(format!("{OUT_OF_GAS}: {OVERFLOW}"));
        }
        if matches!(self.code, op::CREATE | op::CREATE2) {
            let size = self.args[2].saturating_to::<u64>();
            if size > MAX_INITCODE {
                return Some(format!(
                    "{OUT_OF_GAS}: max initcode size exceeded: size {size}"
                ));
            }
        }
        if self.code == op::RETURNDATACOPY {
            let price = |words: u64| words * 3 + words * words / 512;
            let old = (self.memory as u64).div_ceil(32);
            let words = self.args[2].saturating_to::<u64>().div_ceil(32);
            let expand = price(size.div_ceil(32).max(old)) - price(old);
            if gas < expand + words * 3 {
                return Some(OUT_OF_GAS.into());
            }
        }
        None
    }

    /// Bytes of memory before the step. Only for opcodes that touch memory.
    pub fn memory(&self) -> u64 {
        self.memory as u64
    }

    /// The operand at `i` from the top. Only for opcodes that touch memory.
    pub fn arg(&self, i: usize) -> U256 {
        self.args[i]
    }

    /// The memory this step needs, or `None` if the size overflows.
    pub fn memory_size(&self) -> Option<u64> {
        let a = &self.args;
        let end = |offset: U256, len: U256| -> Option<u64> {
            let len = u64::try_from(len).ok()?;
            if len == 0 {
                return Some(0);
            }
            u64::try_from(offset).ok()?.checked_add(len)
        };
        let size = match self.code {
            op::MLOAD | op::MSTORE => end(a[0], U256::from(32)),
            op::MSTORE8 => end(a[0], U256::from(1)),
            op::CALLDATACOPY | op::CODECOPY | op::RETURNDATACOPY => {
                end(a[0], a[2])
            }
            op::EXTCODECOPY => end(a[1], a[3]),
            op::CREATE | op::CREATE2 => end(a[1], a[2]),
            op::CALL | op::CALLCODE => {
                Some(end(a[5], a[6])?.max(end(a[3], a[4])?))
            }
            op::DELEGATECALL | op::STATICCALL => {
                Some(end(a[4], a[5])?.max(end(a[2], a[3])?))
            }
            _ => end(a[0], a[1]),
        }?;
        // geth rounds up to words and checks that this fits, too.
        size.checked_add(31).map(|_| size)
    }
}

/// Failures decided between frames rather than by an opcode.
pub(crate) fn describe(result: R) -> &'static str {
    match result {
        R::Revert => "execution reverted",
        R::CallTooDeep => "max call depth exceeded",
        R::OutOfFunds => "insufficient balance for transfer",
        R::CreateCollision => "contract address collision",
        R::CreateContractSizeLimit => "max code size exceeded",
        R::CreateContractStartingWithEF => {
            "invalid code: must not begin with 0xef"
        }
        _ => OUT_OF_GAS,
    }
}

/// geth takes an opcode's gas before it refuses a write in a read-only frame,
/// revm refuses first. This is geth's text if the gas does not suffice.
pub(crate) fn unpaid_write(
    frame: &EthFrame,
    sdb: &Sdb<'_>,
) -> Result<Option<String>> {
    let i = &frame.interpreter;
    if !i.runtime_flag.is_static() {
        return Ok(None);
    }
    let writes = match i.bytecode.opcode() {
        op::SSTORE
        | op::LOG0..=op::LOG4
        | op::CREATE
        | op::CREATE2
        | op::SELFDESTRUCT => true,
        op::CALL => i.stack.peek(2).is_ok_and(|value| !value.is_zero()),
        _ => false,
    };
    if !writes {
        return Ok(None);
    }
    Ok(Prices::new().of(frame, sdb)?.failure)
}

/// Constant gas and operand count of the opcodes that touch memory.
#[inline]
pub(crate) fn memory_op(code: u8) -> Option<(u64, usize)> {
    Some(match code {
        op::KECCAK256 => (30, 2),
        op::CALLDATACOPY | op::CODECOPY | op::RETURNDATACOPY => (3, 3),
        op::EXTCODECOPY => (100, 4),
        op::MLOAD => (3, 1),
        op::MSTORE | op::MSTORE8 => (3, 2),
        op::LOG0..=op::LOG4 | op::RETURN | op::REVERT => (0, 2),
        op::CREATE => (32_000, 3),
        op::CREATE2 => (32_000, 4),
        op::CALL | op::CALLCODE => (100, 7),
        op::DELEGATECALL | op::STATICCALL => (100, 6),
        _ => return None,
    })
}

/// Opcodes that revm knows from upgrades after Shanghai, and INVALID.
pub(crate) fn is_later(code: u8) -> bool {
    matches!(code, 0x1e | 0x49..=0x4f | op::TLOAD | op::TSTORE | op::MCOPY | 0xa5..=0xef | 0xf6..=0xf9)
        || matches!(code, 0xfb | 0xfc | op::INVALID)
}

/// geth names some opcodes that it does not run.
fn undefined(code: u8) -> String {
    match later_name(code) {
        Some(name) => format!("invalid opcode: {name}"),
        None => format!("invalid opcode: opcode {code:#x} not defined"),
    }
}

/// geth's name for any opcode, run or not.
pub(crate) fn name(code: u8) -> std::borrow::Cow<'static, str> {
    if let Some(name) = later_name(code) {
        return name.into();
    }
    match OpCode::new(code) {
        Some(o) if !is_later(code) => o.as_str().into(),
        _ => format!("opcode {code:#x} not defined").into(),
    }
}

fn later_name(code: u8) -> Option<&'static str> {
    Some(match code {
        0x49 => "BLOBHASH",
        0x4a => "BLOBBASEFEE",
        0x5c => "TLOAD",
        0x5d => "TSTORE",
        0x5e => "MCOPY",
        0xd0 => "DATALOAD",
        0xd1 => "DATALOADN",
        0xd2 => "DATASIZE",
        0xd3 => "DATACOPY",
        0xe0 => "RJUMP",
        0xe1 => "RJUMPI",
        0xe2 => "RJUMPV",
        0xe3 => "CALLF",
        0xe4 => "RETF",
        0xe5 => "JUMPF",
        0xe6 => "DUPN",
        0xe7 => "SWAPN",
        0xe8 => "EXCHANGE",
        0xec => "EOFCREATE",
        0xee => "RETURNCONTRACT",
        0xf7 => "RETURNDATALOAD",
        0xf8 => "EXTCALL",
        0xf9 => "EXTDELEGATECALL",
        0xfb => "EXTSTATICCALL",
        0xfe => "INVALID",
        _ => return None,
    })
}

pub(crate) fn is_call(code: u8) -> bool {
    matches!(
        code,
        op::CALL | op::CALLCODE | op::DELEGATECALL | op::STATICCALL
    )
}
