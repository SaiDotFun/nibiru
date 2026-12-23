//! The oracle precompile at `0x801`: a port of `evm/precompile/oracle.go`.
//!
//! It asks the x-oracle adapter, a Wasm contract, for the price of a pair.

use crate::abi::{self, Type, Value};
use crate::ethereum_tx::json_string;
use crate::exec::Evm;
use crate::layout::EVM;
use crate::method::{self, take, Method, Named, Outcome, Run};
use crate::precompile::{Precompile, PrecompileCall, PrecompileOutput, ORACLE};
use crate::wasm::{WasmError, WasmState};
use nibiru_node_store::store_key;
use nibiru_node_types::{KvRead, Result};
use revm::primitives::{Address, U256};
use serde::Deserialize;

/// Asks a contract: its address, then the message.
pub type ContractQuery<'a> =
    &'a dyn Fn(
        WasmState<'_>,
        &[u8],
        &[u8],
    ) -> std::result::Result<Vec<u8>, WasmError>;

pub struct OraclePrecompile<'a> {
    pub query: ContractQuery<'a>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Rate {
    price_18: String,
    update_time_seconds: Option<u64>,
}

impl Precompile for OraclePrecompile<'_> {
    fn address(&self) -> Address {
        ORACLE
    }

    fn run(
        &self,
        evm: &mut Evm<'_>,
        call: &PrecompileCall,
    ) -> Result<PrecompileOutput> {
        let methods: [Method<Self>; 2] = [
            Method {
                signature: "queryExchangeRate(string)",
                args: &[Type::String],
                mutates: false,
                run: |r, a| {
                    let (price, seconds) = r.price(a)?;
                    let millis = seconds.wrapping_mul(1000);
                    Ok(words(&[price, U256::from(millis), r.height()]))
                },
            },
            Method {
                signature: "chainLinkLatestRoundData(string)",
                args: &[Type::String],
                mutates: false,
                run: |r, a| {
                    let (price, seconds) = r.price(a)?;
                    let time = U256::from(seconds);
                    // The round has no meaning: Go answers 420.
                    let round = U256::from(420);
                    Ok(words(&[r.height(), price, time, time, round]))
                },
            },
        ];
        method::run(
            evm,
            call,
            self,
            ORACLE,
            "precompileOracle",
            Named::None,
            &methods,
        )
    }
}

fn words(values: &[U256]) -> Vec<u8> {
    values.iter().flat_map(|v| abi::uint(*v)).collect()
}

/// `parseAdapterPrice18`. Like Go's ABI encoder, it keeps the low 256 bits.
fn price_18(text: &str) -> std::result::Result<U256, String> {
    let (negative, digits) = match text.strip_prefix('-') {
        Some(digits) => (true, digits),
        None => (false, text.strip_prefix('+').unwrap_or(text)),
    };
    if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return Err(format!("invalid adapter price_18 {text:?}"));
    }
    if negative && digits.bytes().any(|b| b != b'0') {
        return Err(format!("adapter price_18 must be non-negative: {text}"));
    }
    let ten = U256::from(10);
    Ok(digits.bytes().fold(U256::ZERO, |n, b| {
        n.wrapping_mul(ten).wrapping_add(U256::from(b - b'0'))
    }))
}

impl Run<'_, '_, OraclePrecompile<'_>> {
    fn height(&self) -> U256 {
        U256::from(self.evm.block.height)
    }

    /// The price of the pair in the arguments and the second it is from.
    fn price(&mut self, args: Vec<Value>) -> Outcome<(U256, u64)> {
        let [pair] = take(args);
        let pair = pair.string();
        if pair.is_empty() {
            return Err("pair cannot be empty".to_string().into());
        }
        let adapter = self
            .kv()
            .get(&store_key(EVM, b"\x09x-oracle\0"))?
            .ok_or_else(|| {
                "x-oracle wasm plugin is not configured: collections: not \
                 found: 'sdk.AccAddress' with key x-oracle"
                    .to_string()
            })?;
        if adapter.is_empty() {
            return Err("x-oracle wasm plugin address is empty"
                .to_string()
                .into());
        }
        let msg = format!(
            r#"{{"legacy_exchange_rate":{{"symbol":{}}}}}"#,
            json_string(&pair)
        );
        let query = self.with.query;
        let answer = query(self.wasm_state(), &adapter, msg.as_bytes())?;
        // The text for an answer that is not a rate differs from Go's.
        let rate: Rate =
            serde_json::from_slice(&answer).map_err(|e| e.to_string())?;
        let seconds = rate.update_time_seconds.unwrap_or_default();
        Ok((price_18(&rate.price_18)?, seconds))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn prices_are_whole_numbers() {
        assert_eq!(price_18("1500"), Ok(U256::from(1500)));
        assert_eq!(price_18("-0"), Ok(U256::ZERO));
        for text in ["", "-", "-5", "1.5", "1e3"] {
            assert!(price_18(text).is_err(), "{text}");
        }
    }
}
