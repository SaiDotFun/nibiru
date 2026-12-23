//! Precompiled contracts: the interface for Nibiru's own, and the standard
//! set of the Berlin rules plus P-256 at `0x100`.

use crate::exec::Evm;
use nibiru_node_types::{Error, Result};
use revm::precompile::{
    secp256r1, PrecompileHalt, PrecompileStatus, Precompiles,
};
use revm::primitives::{address, b256, Address, Bytes, B256, U256};

pub const P256: Address = address!("0000000000000000000000000000000000000100");
pub const FUNTOKEN: Address =
    address!("0000000000000000000000000000000000000800");
pub const ORACLE: Address = address!("0000000000000000000000000000000000000801");
pub const WASM: Address = address!("0000000000000000000000000000000000000802");

/// Every address that starts a transaction warm.
pub const ALL: [Address; 13] = {
    let mut all = [P256; 13];
    let mut i = 0;
    while i < 9 {
        let mut raw = [0u8; 20];
        raw[19] = i as u8 + 1;
        all[i] = Address::new(raw);
        i += 1;
    }
    all[10] = FUNTOKEN;
    all[11] = ORACLE;
    all[12] = WASM;
    all
};

const P256_GAS: u64 = 3_400;

/// One call to a precompile.
#[derive(Clone, Debug)]
pub struct PrecompileCall {
    /// The account a state change may act for: the caller, or for a
    /// DELEGATECALL the `true_caller` of the calling frame.
    pub true_caller: Address,
    pub value: U256,
    pub input: Bytes,
    pub gas_limit: u64,
    /// Whether the call may not change state.
    pub read_only: bool,
}

#[derive(Clone, Debug, Default)]
pub struct PrecompileOutput {
    pub output: Bytes,
    pub gas_used: u64,
    /// Set for a failed call. It consumes all gas, its writes are dropped,
    /// and `output` is still returned to the caller.
    pub error: Option<String>,
}

/// A stateful precompile. Writes go to `evm.state().store`, the branch of the
/// calling frame. `Err` means the node failed, not the call.
pub trait Precompile {
    fn address(&self) -> Address;
    fn run(
        &self,
        evm: &mut Evm<'_>,
        call: &PrecompileCall,
    ) -> Result<PrecompileOutput>;
}

pub(crate) fn is_standard(addr: &Address) -> bool {
    *addr == P256 || Precompiles::berlin().contains(addr)
}

pub(crate) fn run_standard(
    addr: &Address,
    input: &[u8],
    gas: u64,
) -> Result<PrecompileOutput> {
    let failed = |e: &str| PrecompileOutput {
        error: Some(e.into()),
        ..Default::default()
    };
    if *addr == P256 {
        // Unlike RIP-7212, a bad length fails and a bad signature returns zero.
        return Ok(if gas < P256_GAS {
            failed("out of gas")
        } else if input.len() != 160 {
            failed(&format!(
                "precompile error: failed to run precompileP256: invalid input length: want 160, got {}",
                input.len()
            ))
        } else {
            let word =
                B256::with_last_byte(secp256r1::verify_impl(input).into());
            PrecompileOutput {
                output: word.into(),
                gas_used: P256_GAS,
                error: None,
            }
        });
    }
    let p = Precompiles::berlin()
        .get(addr)
        .ok_or_else(|| Error::Invalid(format!("no precompile at {addr}")))?;
    let out = p
        .execute(input, gas, 0)
        .map_err(|e| Error::Invalid(e.to_string()))?;
    Ok(match out.status {
        PrecompileStatus::Success => PrecompileOutput {
            output: out.bytes,
            gas_used: out.gas_used,
            error: None,
        },
        PrecompileStatus::Halt(h) => failed(match h {
            PrecompileHalt::Blake2WrongLength => "invalid input length",
            PrecompileHalt::Blake2WrongFinalIndicatorFlag => {
                "invalid final flag"
            }
            PrecompileHalt::Bn254FieldPointNotAMember
                if reaches_modulus(input) =>
            {
                "bn256: coordinate equals modulus"
            }
            PrecompileHalt::Bn254FieldPointNotAMember => {
                "bn256: coordinate exceeds modulus"
            }
            PrecompileHalt::Bn254AffineGFailedToCreate => {
                "bn256: malformed point"
            }
            PrecompileHalt::Bn254PairLength => "bad elliptic curve pairing size",
            _ => "out of gas",
        }),
        PrecompileStatus::Revert => failed("execution reverted"),
    })
}

/// Whether the first coordinate outside the bn254 field is the modulus itself,
/// which geth reports in other words.
fn reaches_modulus(input: &[u8]) -> bool {
    let modulus = U256::from_be_bytes(
        b256!(
            "30644e72e131a029b85045b68181585d97816a916871ca8d3c208c16d87cfd47"
        )
        .0,
    );
    input
        .chunks_exact(32)
        .map(U256::from_be_slice)
        .find(|x| *x >= modulus)
        .is_some_and(|x| x == modulus)
}
