//! The oracle precompile at `0x801`: a port of `evm/precompile/oracle.go`.
//!
//! Prices come from the oracle adapter, a Wasm contract that the EVM
//! parameters name.

use crate::abi::{self, Type, Value};
use crate::exec::Evm;
use crate::layout::EVM;
use crate::method::{self, take, Method, Naming, Outcome, Run};
use crate::precompile::{Precompile, PrecompileCall, PrecompileOutput, ORACLE};
use crate::text;
use crate::wasm::WasmContracts;
use nibiru_node_store::store_key;
use nibiru_node_tx::syntax_error;
use nibiru_node_types::{KvRead, Result};
use revm::primitives::{Address, U256};
use serde::de::{Deserializer, MapAccess, Visitor};
use serde_json::value::RawValue;

pub struct OraclePrecompile<'a> {
    pub contracts: &'a dyn WasmContracts,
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
                run: |r, a| r.exchange_rate(a),
            },
            Method {
                signature: "chainLinkLatestRoundData(string)",
                args: &[Type::String],
                mutates: false,
                run: |r, a| r.latest_round(a),
            },
        ];
        let naming = Naming::Never;
        method::run(
            evm,
            call,
            self,
            ORACLE,
            "precompileOracle",
            naming,
            &methods,
        )
    }
}

impl Run<'_, '_, OraclePrecompile<'_>> {
    fn exchange_rate(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let (price, seconds) = self.price(args)?;
        let words = [
            price,
            U256::from(seconds.wrapping_mul(1000)),
            U256::from(self.evm.block.height),
        ];
        Ok(abi::encode(&words.map(Some), &[]))
    }

    /// Chainlink's `latestRoundData`. Go answers 420 for `answeredInRound`.
    fn latest_round(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let (price, seconds) = self.price(args)?;
        let (round, time) =
            (U256::from(self.evm.block.height), U256::from(seconds));
        let words = [round, price, time, time, U256::from(420)];
        Ok(abi::encode(&words.map(Some), &[]))
    }

    /// The price with 18 decimals, and when it was last updated.
    fn price(&mut self, args: Vec<Value>) -> Outcome<(U256, u64)> {
        let [pair] = take(args);
        let pair = pair.string();
        if pair.is_empty() {
            return Err("pair cannot be empty".to_string().into());
        }
        let key = store_key(EVM, b"\x09x-oracle\0");
        let adapter = self.kv().get(&key)?.ok_or_else(|| {
            "x-oracle wasm plugin is not configured: collections: not found: 'sdk.AccAddress' with key x-oracle".to_string()
        })?;
        if adapter.is_empty() {
            return Err("x-oracle wasm plugin address is empty"
                .to_string()
                .into());
        }
        let query = format!(
            "{{\"legacy_exchange_rate\":{{\"symbol\":{}}}}}",
            text::json_string(&pair)
        );
        let contracts = self.with.contracts;
        let answer =
            contracts.query(self.wasm_state(), &adapter, query.as_bytes())?;
        let answer = Answer::read(&answer)?;
        let price = parse_price(&answer.price_18)?;
        Ok((price, answer.update_time_seconds.unwrap_or(0)))
    }
}

/// `big.Int.SetString` in base 10, then the ABI's cut to 256 bits.
fn parse_price(given: &str) -> std::result::Result<U256, String> {
    let digits = given.strip_prefix(['+', '-']).unwrap_or(given);
    if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return Err(format!("invalid adapter price_18 {}", text::quote(given)));
    }
    if given.starts_with('-') && digits.bytes().any(|b| b != b'0') {
        return Err(format!("adapter price_18 must be non-negative: {given}"));
    }
    let ten = U256::from(10);
    Ok(digits.bytes().fold(U256::ZERO, |n, b| {
        n.wrapping_mul(ten).wrapping_add(U256::from(b - b'0'))
    }))
}

/// `XOracleAdapterLegacyExchangeRateResp`. The other fields are only checked.
#[derive(Debug, Default, PartialEq)]
struct Answer {
    price_18: String,
    update_time_seconds: Option<u64>,
}

impl Answer {
    /// `json.Unmarshal`: keys match in any case, the last one counts, `null`
    /// leaves a plain field as it is, and the first wrong type is the error.
    fn read(json: &[u8]) -> std::result::Result<Self, String> {
        if let Some(e) = syntax_error(json) {
            return Err(e);
        }
        let json = replace_unpaired(text::replace_invalid(json));
        let value: &RawValue =
            serde_json::from_str(&json).map_err(|e| e.to_string())?;
        let mut answer = Self::default();
        let mut wrong = None;
        if kind(value.get()) != "object" {
            if value.get() != "null" {
                wrong = Some(format!(
                    "json: cannot unmarshal {} into Go value of type oracle.XOracleAdapterLegacyExchangeRateResp",
                    kind(value.get())
                ));
            }
        } else {
            let mut de = serde_json::Deserializer::from_str(value.get());
            let fields =
                de.deserialize_map(Fields).map_err(|e| e.to_string())?;
            for (key, value) in fields {
                let set = answer.set(&key.to_ascii_lowercase(), value.get());
                wrong = wrong.or(set.err());
            }
        }
        wrong.map_or(Ok(answer), Err)
    }

    fn set(&mut self, key: &str, json: &str) -> std::result::Result<(), String> {
        let refuse = |what: &str, want: &str| {
            Err(format!(
                "json: cannot unmarshal {what} into Go struct field XOracleAdapterLegacyExchangeRateResp.{key} of type {want}"
            ))
        };
        let (max, want) = match key {
            "symbol" | "price_18" | "price_decimal" => {
                match kind(json) {
                    "null" => {}
                    "string" if key != "price_18" => {}
                    "string" => {
                        self.price_18 = serde_json::from_str(json)
                            .map_err(|e| e.to_string())?;
                    }
                    other => return refuse(other, "string"),
                }
                return Ok(());
            }
            "token_index" => (u64::from(u16::MAX), "uint16"),
            "decimals" => (u64::from(u8::MAX), "uint8"),
            "update_time_seconds" => (u64::MAX, "uint64"),
            _ => return Ok(()),
        };
        let number = match kind(json) {
            "null" => None,
            "number" => match json.parse::<u64>() {
                Ok(n) if n <= max => Some(n),
                _ => return refuse(&format!("number {json}"), want),
            },
            other => return refuse(other, want),
        };
        if key == "update_time_seconds" {
            self.update_time_seconds = number;
        }
        Ok(())
    }
}

/// Go reads half of a surrogate pair in valid JSON as U+FFFD, `serde_json`
/// refuses it.
fn replace_unpaired(mut json: String) -> String {
    let unit = |json: &str, at: usize| {
        let digits = json.get(at..at + 6)?.strip_prefix("\\u")?;
        u16::from_str_radix(digits, 16).ok()
    };
    let mut at = 0;
    while let Some(next) = json[at..].find('\\') {
        at += next;
        at += match unit(&json, at) {
            None => 2,
            Some(0xD800..=0xDBFF)
                if matches!(unit(&json, at + 6), Some(0xDC00..=0xDFFF)) =>
            {
                12
            }
            Some(0xD800..=0xDFFF) => {
                json.replace_range(at + 2..at + 6, "fffd");
                6
            }
            Some(_) => 6,
        };
    }
    json
}

/// What Go calls the type of a JSON value.
fn kind(json: &str) -> &'static str {
    match json.as_bytes()[0] {
        b'"' => "string",
        b'{' => "object",
        b'[' => "array",
        b'n' => "null",
        b't' | b'f' => "bool",
        _ => "number",
    }
}

/// Every key of an object in order, repeated ones too.
struct Fields;

impl<'de> Visitor<'de> for Fields {
    type Value = Vec<(String, &'de RawValue)>;

    fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("an object")
    }

    fn visit_map<M: MapAccess<'de>>(
        self,
        mut map: M,
    ) -> std::result::Result<Self::Value, M::Error> {
        let mut out = vec![];
        while let Some(entry) = map.next_entry()? {
            out.push(entry);
        }
        Ok(out)
    }
}
