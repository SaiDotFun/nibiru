//! The Wasm precompile at `0x802`: a port of `evm/precompile/wasm.go`.
//!
//! The Wasm module itself is behind [`WasmContracts`], so this crate does not
//! depend on the VM.

use crate::abi::{self, Type, Value};
use crate::address::parse_bech32;
use crate::exec::Evm;
use crate::layout::WASM as STORE;
use crate::method::{self, take, Context, Fail, Method, Naming, Outcome, Run};
use crate::precompile::{Precompile, PrecompileCall, PrecompileOutput, WASM};
use crate::text;
use nibiru_node_fees::{bech32_address, Coin};
use nibiru_node_store::store_key;
use nibiru_node_types::{
    BlockCtx, Error, Event, GasMeter, KvRead, KvWrite, Result,
};
use revm::primitives::{Address, U256};

/// What a Wasm call may change. `store` does not charge gas; the callee does,
/// on `gas`. After an error the EVM drops the writes and events.
pub struct WasmState<'a> {
    pub block: &'a BlockCtx,
    pub store: &'a mut dyn KvWrite,
    pub gas: &'a mut dyn GasMeter,
    pub events: &'a mut Vec<Event>,
}

#[derive(Debug)]
pub enum WasmError {
    OutOfGas,
    /// The call failed. The EVM caller sees this text.
    Failed(String),
    /// Where the Go node panics. The EVM caller sees no text.
    Panicked(String),
    /// The node failed, not the call.
    Node(Error),
}

pub struct Instantiate<'a> {
    pub creator: &'a [u8],
    /// Bech32, or empty for no admin. Any bytes, as for `label`.
    pub admin: &'a [u8],
    pub code_id: u64,
    pub msg: &'a [u8],
    /// Any bytes: the check must refuse a label that is not UTF-8.
    pub label: &'a [u8],
    pub funds: &'a [Coin],
}

/// The Wasm module, as the EVM sees it. Addresses are raw bytes.
pub trait WasmContracts {
    /// `RawContractMessage.ValidateBasic`.
    fn check_json(&self, msg: &[u8]) -> std::result::Result<(), String>;
    /// `MsgInstantiateContract.ValidateBasic`.
    fn check_instantiate(
        &self,
        msg: &Instantiate<'_>,
    ) -> std::result::Result<(), String>;
    fn execute(
        &self,
        state: WasmState<'_>,
        contract: &[u8],
        caller: &[u8],
        msg: &[u8],
        funds: &[Coin],
    ) -> std::result::Result<Vec<u8>, WasmError>;
    fn query(
        &self,
        state: WasmState<'_>,
        contract: &[u8],
        msg: &[u8],
    ) -> std::result::Result<Vec<u8>, WasmError>;
    /// Returns the new contract's address and data.
    fn instantiate(
        &self,
        state: WasmState<'_>,
        msg: &Instantiate<'_>,
    ) -> std::result::Result<(Vec<u8>, Vec<u8>), WasmError>;
}

impl From<WasmError> for Fail {
    fn from(e: WasmError) -> Self {
        match e {
            WasmError::OutOfGas => Fail::Silent("out of gas".into()),
            WasmError::Failed(e) => Fail::Reason(text::from_bytes(e.as_bytes())),
            WasmError::Panicked(e) => {
                Fail::Silent(format!("unexpected panic in precompile: {e}"))
            }
            WasmError::Node(e) => Fail::Node(e),
        }
    }
}

pub struct WasmPrecompile<'a> {
    pub contracts: &'a dyn WasmContracts,
}

const COIN: Type = Type::Tuple(&[Type::String, Type::Uint]);
const FUNDS: Type = Type::Slice(&COIN);
const EXECUTE: Type = Type::Tuple(&[Type::String, Type::Bytes, FUNDS]);

impl Precompile for WasmPrecompile<'_> {
    fn address(&self) -> Address {
        WASM
    }

    fn run(
        &self,
        evm: &mut Evm<'_>,
        call: &PrecompileCall,
    ) -> Result<PrecompileOutput> {
        use Type::{Bytes as B, String as S, Uint64};
        let methods: [Method<Self>; 5] = [
            Method {
                signature: "execute(string,bytes,(string,uint256)[])",
                args: &[S, B, FUNDS],
                mutates: true,
                run: |r, a| r.execute(a),
            },
            Method {
                signature: "executeMulti((string,bytes,(string,uint256)[])[])",
                args: &[Type::Slice(&EXECUTE)],
                mutates: true,
                run: |r, a| r.execute_multi(a),
            },
            Method {
                signature:
                    "instantiate(string,uint64,bytes,string,(string,uint256)[])",
                args: &[S, Uint64, B, S, FUNDS],
                mutates: true,
                run: |r, a| r.instantiate(a),
            },
            Method {
                signature: "query(string,bytes)",
                args: &[S, B],
                mutates: false,
                run: |r, a| r.query(a),
            },
            Method {
                signature: "queryRaw(string,bytes)",
                args: &[S, B],
                mutates: false,
                run: |r, a| r.query_raw(a),
            },
        ];
        method::run(
            evm,
            call,
            self,
            WASM,
            "precompileWasm",
            Naming::All,
            &methods,
        )
    }
}

fn coins(funds: Value) -> Vec<Coin> {
    let coin = |c: Value| {
        let [denom, amount] = take(c.list());
        Coin::new(denom.string(), amount.uint())
    };
    funds.list().into_iter().map(coin).collect()
}

fn invalid() -> String {
    "invalid method args".into()
}

/// `parseArgContractAddr`.
fn contract_address(text: &str) -> Outcome<Vec<u8>> {
    parse_bech32(text).context(|| {
        format!(
            "type validation failed for (string contractAddr) argument: {text}"
        )
    })
}

/// One `bytes` or `string` return value.
fn single(data: &[u8]) -> Vec<u8> {
    abi::encode(&[None], &[abi::bytes_tail(data)])
}

impl Run<'_, '_, WasmPrecompile<'_>> {
    fn execute(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [contract, msg, funds] = take(args);
        let (msg, funds) = (msg.bytes(), coins(funds));
        let contracts = self.with.contracts;
        let contract = contract_address(&contract.string()).context(invalid)?;
        contracts.check_json(&msg).map_err(|e| {
            let msg = text::from_bytes(&msg);
            format!(
                "{}: type validation failed for ({e}) argument: {msg}",
                invalid()
            )
        })?;
        let caller = self.call.true_caller;
        Ok(single(&contracts.execute(
            self.wasm_state(),
            &contract,
            &caller[..],
            &msg,
            &funds,
        )?))
    }

    fn execute_multi(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [calls] = take(args);
        let contracts = self.with.contracts;
        let caller = self.call.true_caller;
        let mut responses = Vec::new();
        for (i, call) in calls.list().into_iter().enumerate() {
            let at = || format!("execute failed at index {i}");
            let [contract, msg, funds] = take(call.list());
            let (msg, funds) = (msg.bytes(), coins(funds));
            let contract = parse_bech32(&contract.string()).context(at)?;
            contracts
                .check_json(&msg)
                .context(|| format!("{}: error parsing msg args", at()))?;
            let data = contracts
                .execute(self.wasm_state(), &contract, &caller[..], &msg, &funds)
                .context(at)?;
            responses.push(abi::bytes_tail(&data));
        }
        let count = abi::uint(U256::from(responses.len()));
        let items = abi::encode(&vec![None; responses.len()], &responses);
        Ok(abi::encode(&[None], &[[count, items].concat()]))
    }

    fn instantiate(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [admin, code_id, msg, label, funds] = take(args);
        let contracts = self.with.contracts;
        let caller = self.call.true_caller;
        let msg = Instantiate {
            creator: &caller[..],
            admin: &text::to_bytes(&admin.string()),
            code_id: code_id.uint().saturating_to(),
            msg: &msg.bytes(),
            label: &text::to_bytes(&label.string()),
            funds: &coins(funds),
        };
        contracts.check_instantiate(&msg).context(invalid)?;
        let (address, data) = contracts.instantiate(self.wasm_state(), &msg)?;
        let address = bech32_address(&address);
        Ok(abi::encode(
            &[None, None],
            &[abi::bytes_tail(address.as_bytes()), abi::bytes_tail(&data)],
        ))
    }

    fn query(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [contract, msg] = take(args);
        let msg = msg.bytes();
        let contracts = self.with.contracts;
        let contract = contract_address(&contract.string()).context(invalid)?;
        contracts.check_json(&msg).context(invalid)?;
        Ok(single(&contracts.query(
            self.wasm_state(),
            &contract,
            &msg,
        )?))
    }

    fn query_raw(&mut self, args: Vec<Value>) -> Outcome<Vec<u8>> {
        let [contract, key] = take(args);
        let contract = contract_address(&contract.string())?;
        let key = store_key(
            STORE,
            &[&[3], contract.as_slice(), &key.bytes()].concat(),
        );
        Ok(single(&self.kv().get(&key)?.unwrap_or_default()))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn contract_error_keeps_its_bytes() {
        let text = "\u{e9} \u{10ffff} \u{fffd}";
        let Fail::Reason(e) = WasmError::Failed(text.into()).into() else {
            panic!("not a reason");
        };
        assert_eq!(text::to_bytes(&e), text.as_bytes());
    }
}
