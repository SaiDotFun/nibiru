//! Replays Wasm precompile calls recorded from the Go keeper on the node's own
//! Wasm host, and shows how a node connects the two.
//!
//! The chain around the host offers only bank: the recorded contracts ask no
//! other module, and their messages fail before they reach one.

use crate::vectors_test::{replay_file, File};
use crate::{
    FunToken, Instantiate, Precompile, WasmContracts, WasmError, WasmPrecompile,
    WasmState,
};
use nibiru_node_fees::{
    bech32_address, check_recipient, check_send_enabled, Bank, Coin, NativeBank,
};
use nibiru_node_store::{apply, Overlay};
use nibiru_node_types::{
    self as types, AnyMsg, BlockCtx, Event, ExecResult, GasMeter, KvRead,
    KvWrite,
};
use nibiru_node_wasm_host::proto::{
    MsgInstantiateContract, MsgInstantiateContractResponse,
};
use nibiru_node_wasm_host::{
    decode_address, validate_contract_json, Chain, ChainQuery, Config, Ctx,
    Error, Result, State, ValidateBasic, WasmHost,
};
use nibiru_std::proto::cosmos::base::v1beta1::Coin as ProtoCoin;
use prost::Message;
use serde_json::value::RawValue;
use std::path::Path;
use std::sync::Arc;

/// The host, and where in it the EVM runs. `ctx` is a new one for a
/// transaction. If a contract's message or query runs the EVM, it is a clone of
/// that contract's, so that query depth and policy go on.
struct HostContracts<'a> {
    host: &'a WasmHost,
    ctx: Ctx<'a>,
}

impl From<Error> for WasmError {
    fn from(e: Error) -> Self {
        match e {
            Error::OutOfGas => WasmError::OutOfGas,
            Error::Abci { .. } => WasmError::Failed(e.to_string()),
            Error::Panic(e) => WasmError::Panicked(e),
            Error::Store(e) => WasmError::Node(types::Error::Store(e)),
        }
    }
}

/// Runs a call on a layer of its own, because the host has to undo writes.
fn on_layer<T>(
    state: WasmState<'_>,
    run: impl FnOnce(&mut State) -> Result<T>,
) -> std::result::Result<T, WasmError> {
    let mut store = Overlay::new(&*state.store as &dyn KvRead);
    let out = run(&mut State {
        store: &mut store,
        gas: state.gas,
        events: state.events,
    })?;
    let writes = store.into_batch();
    apply(writes, state.store).map_err(WasmError::Node)?;
    Ok(out)
}

fn message(msg: &Instantiate<'_>) -> MsgInstantiateContract {
    MsgInstantiateContract {
        sender: bech32_address(msg.creator).into(),
        admin: msg.admin.into(),
        code_id: msg.code_id,
        label: msg.label.into(),
        msg: msg.msg.into(),
        funds: msg
            .funds
            .iter()
            .map(|c| ProtoCoin {
                denom: c.denom.clone(),
                amount: c.amount.to_string(),
            })
            .collect(),
    }
}

impl WasmContracts for HostContracts<'_> {
    fn check_json(&self, msg: &[u8]) -> std::result::Result<(), String> {
        validate_contract_json(msg).map_err(|e| e.to_string())
    }

    fn check_instantiate(
        &self,
        msg: &Instantiate<'_>,
    ) -> std::result::Result<(), String> {
        message(msg).validate_basic().map_err(|e| e.to_string())
    }

    fn execute(
        &self,
        state: WasmState<'_>,
        contract: &[u8],
        caller: &[u8],
        msg: &[u8],
        funds: &[Coin],
    ) -> std::result::Result<Vec<u8>, WasmError> {
        let data = on_layer(state, |state| {
            self.host
                .execute(&self.ctx, state, contract, caller, msg, funds)
        })?;
        Ok(data.unwrap_or_default())
    }

    fn query(
        &self,
        state: WasmState<'_>,
        contract: &[u8],
        msg: &[u8],
    ) -> std::result::Result<Vec<u8>, WasmError> {
        on_layer(state, |state| {
            self.host.query_smart(&self.ctx, state, contract, msg)
        })
    }

    fn instantiate(
        &self,
        state: WasmState<'_>,
        msg: &Instantiate<'_>,
    ) -> std::result::Result<(Vec<u8>, Vec<u8>), WasmError> {
        let call = AnyMsg {
            type_url: "/cosmwasm.wasm.v1.MsgInstantiateContract".into(),
            value: message(msg).encode_to_vec(),
        };
        let response = on_layer(state, |state| {
            self.host
                .run_message_as(&self.ctx, state, msg.creator, &call)
        })?;
        let bad = |e: String| WasmError::Node(types::Error::Invalid(e));
        let response = MsgInstantiateContractResponse::decode(&response[..])
            .map_err(|e| bad(e.to_string()))?;
        let address = decode_address(&response.address).map_err(bad)?;
        Ok((address, response.data))
    }
}

struct BankOnly;

fn refused<T>(what: &str) -> Result<T> {
    Err(Error::undefined(format!("{what} is not part of this test")))
}

impl Chain for BankOnly {
    fn bank(&self) -> &dyn Bank {
        &NativeBank
    }

    fn check_transfer(
        &self,
        store: &mut dyn KvWrite,
        to: &[u8],
        coins: &[Coin],
    ) -> Result<()> {
        check_send_enabled(store, coins)?;
        Ok(check_recipient(to, &bech32_address(to))?)
    }

    fn check_deployer(
        &self,
        _: &BlockCtx,
        _: &mut dyn KvWrite,
        _: &[u8],
    ) -> Result<()> {
        // The recorded chain lets everyone store code.
        Ok(())
    }

    fn execute(
        &self,
        _: &Ctx,
        _: &mut dyn KvWrite,
        _: &mut dyn GasMeter,
        _: &[u8],
        _: &AnyMsg,
    ) -> Result<ExecResult> {
        refused("a message of another module")
    }

    fn query(
        &self,
        _: &Ctx,
        _: &mut dyn KvWrite,
        _: &mut dyn GasMeter,
        _: &ChainQuery,
    ) -> Result<Vec<u8>> {
        refused("a query of another module")
    }

    fn on_instantiate(
        &self,
        _: &Ctx,
        _: &mut dyn KvWrite,
        _: &mut dyn GasMeter,
        _: &[u8],
    ) -> Result<Vec<Event>> {
        // The recorded chain has no alias registry, so Go does nothing.
        Ok(vec![])
    }

    fn role_message(
        &self,
        _: &Ctx,
        _: &mut dyn KvWrite,
        _: &mut dyn GasMeter,
        _: &mut Vec<Event>,
        _: &str,
        _: &RawValue,
    ) -> Result<()> {
        refused("a role message")
    }

    fn role_effect(
        &self,
        _: &Ctx,
        _: Option<&[u8]>,
        _: &mut dyn KvWrite,
        _: &mut dyn GasMeter,
        _: &mut Vec<Event>,
        _: &str,
        _: &RawValue,
    ) -> Result<()> {
        refused("a role message")
    }
}

pub(crate) fn replay(text: &str) -> Vec<String> {
    let file: File = serde_json::from_str(text).unwrap();
    let dir = tempfile::tempdir().unwrap();
    let config = Config {
        dir: dir.path().into(),
        memory_cache_mib: 100,
        authority: String::new(),
    };
    let host = WasmHost::new(config, Arc::new(BankOnly)).unwrap();
    let root = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../..");
    for path in &file.wasm_files {
        let code = std::fs::read(root.join(path)).unwrap();
        host.restore_code(&code).unwrap();
    }
    let block = file.block.ctx();
    let contracts = HostContracts {
        host: &host,
        ctx: Ctx::new(&block),
    };
    let wasm = WasmPrecompile {
        contracts: &contracts,
    };
    let precompiles: [&dyn Precompile; 2] = [&FunToken, &wasm];
    replay_file(&file, &precompiles, &Default::default())
}
