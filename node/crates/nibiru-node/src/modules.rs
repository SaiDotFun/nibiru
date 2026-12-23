//! Routes messages and queries to the modules, and gives contracts their view
//! of the rest of the chain.

use std::sync::{Arc, Mutex, OnceLock, Weak};

use nibiru_node_ante::EvmMempool;
use nibiru_node_fees::{
    self as fees, check_recipient, check_send_enabled, validate_denom, Bank,
    BankModule, Coin, GasKv, MinGasPrice, NativeBank, MSG_MULTI_SEND, MSG_SEND,
    U256,
};
use nibiru_node_store::{apply, store_key, Overlay};
use nibiru_node_tx::message_signers;
use nibiru_node_types::{
    AnyMsg, BlockCtx, Event, ExecResult, GasMeter, KvRead, KvWrite,
};
use nibiru_node_wasm_host::{
    self as wasm, encode_address, sdk, Chain, ChainQuery, Ctx, State, WasmHost,
};
use nibiru_std::cw::{BankQuery, SystemError};
use serde::Serialize;
use serde_json::{json, value::RawValue, Value};

use crate::effects::apply_role_effect;
use crate::evm::{self, MSG_ETHEREUM_TX};
use crate::evm_messages::{self, register_alias};
use crate::gov::{apply_gov_message, GOV};
use crate::messages::{self, json_coin};
use crate::messages_tokenfactory::{apply_bank_message, TOKENFACTORY};
use crate::mint::{apply_mint_message, MINT};
use crate::sudo::sudoers;
use crate::tx::go_json;
use crate::Result;
use crate::{contract_query, contract_query_modules, custom_query};

/// The chain on which only root and `wasm_deployer` members may store code.
const GUARDED_CHAIN: &str = "cataclysm-1";
pub(crate) const WASM_PREFIX: &str = "/cosmwasm.wasm.v1.";

pub(crate) struct Modules {
    pub wasm: Arc<WasmHost>,
    pub min_gas_prices: Vec<MinGasPrice>,
    pub evm_mempool: Mutex<EvmMempool>,
}

impl Modules {
    pub fn new(
        config: wasm::Config,
        min_gas_prices: Vec<MinGasPrice>,
    ) -> Result<Self> {
        Ok(Self {
            wasm: NodeChain::start(config)?.1,
            min_gas_prices,
            evm_mempool: Mutex::default(),
        })
    }

    /// Checks a message before anyone pays for it.
    pub fn validate(&self, msg: &AnyMsg) -> Result<()> {
        match msg.type_url.as_str() {
            MSG_SEND | MSG_MULTI_SEND => Ok(BankModule::validate(msg)?),
            // shortcut: Go also validates Wasm messages here, before the fee is
            // taken. Call the Wasm host's check once it has one.
            url if url.starts_with(WASM_PREFIX) => Ok(()),
            _ if messages::validate(msg)? => Ok(()),
            _ if evm_messages::validate(msg)? => Ok(()),
            _ => Err(unknown_message(msg).into()),
        }
    }

    /// Runs a message for `signer`. After an error the caller drops the writes.
    pub fn execute(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        signer: &[u8],
        msg: &AnyMsg,
    ) -> Result<ExecResult> {
        if !msg.type_url.starts_with(WASM_PREFIX) {
            return Ok(run_module(&self.wasm, ctx, store, gas, signer, msg)?);
        }
        let before = gas.used();
        let mut events = vec![];
        let mut branch = Overlay::new(&*store);
        let state = &mut State {
            store: &mut branch,
            gas: &mut *gas,
            events: &mut events,
        };
        let data = self.wasm.run_message_as(ctx, state, signer, msg)?;
        apply(branch.into_batch(), store)?;
        Ok(ExecResult {
            data,
            events,
            gas_used: gas.used() - before,
        })
    }
}

/// `ValidateBasic` of a message that a contract sends. A message without a
/// handler passes, because Go looks for the handler last.
fn validate_basic(msg: &AnyMsg) -> wasm::Result<()> {
    match msg.type_url.as_str() {
        MSG_SEND | MSG_MULTI_SEND => BankModule::validate(msg)?,
        MSG_ETHEREUM_TX => {
            evm::validate(msg).map_err(fees::Error::from)?;
        }
        _ => {
            messages::validate(msg)?;
            evm_messages::validate(msg)?;
        }
    }
    Ok(())
}

pub(crate) fn unknown_message(msg: &AnyMsg) -> fees::Error {
    fees::sdk::unknown_request(format!("can't route message {}", msg.type_url))
}

/// Runs a message of a native module or of a module that is a contract now.
pub(crate) fn run_module(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    signer: &[u8],
    msg: &AnyMsg,
) -> wasm::Result<ExecResult> {
    if let Some(result) = messages::run(host, ctx, store, gas, msg)? {
        return Ok(result);
    }
    match evm_messages::run(host, ctx, store, gas, msg)? {
        Some(result) => Ok(result),
        None => Ok(run_native(store, gas, signer, msg)?),
    }
}

fn run_native(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    signer: &[u8],
    msg: &AnyMsg,
) -> fees::Result<ExecResult> {
    match msg.type_url.as_str() {
        MSG_SEND | MSG_MULTI_SEND => {
            BankModule::run(store, gas, &fees::bech32_address(signer), msg)
        }
        _ => Err(unknown_message(msg)),
    }
}

/// What contracts reach outside the `wasm` store.
#[derive(Default)]
pub(crate) struct NodeChain {
    /// The host that calls this, for messages that call another contract.
    host: OnceLock<Weak<WasmHost>>,
}

impl NodeChain {
    /// The chain and the host of its contracts, which know each other.
    pub fn start(
        config: wasm::Config,
    ) -> wasm::Result<(Arc<Self>, Arc<WasmHost>)> {
        let chain = Arc::new(Self::default());
        let wasm = Arc::new(WasmHost::new(config, chain.clone())?);
        let _ = chain.host.set(Arc::downgrade(&wasm));
        Ok((chain, wasm))
    }

    fn wasm_host(&self) -> wasm::Result<Arc<WasmHost>> {
        self.host
            .get()
            .and_then(Weak::upgrade)
            .ok_or_else(|| wasm::Error::Store("no Wasm host is set".into()))
    }
}

impl Chain for NodeChain {
    fn bank(&self) -> &dyn Bank {
        &NativeBank
    }

    fn check_transfer(
        &self,
        store: &mut dyn KvWrite,
        to: &[u8],
        coins: &[Coin],
    ) -> wasm::Result<()> {
        check_send_enabled(&*store, coins)?;
        Ok(check_recipient(to, &encode_address(to))?)
    }

    fn check_deployer(
        &self,
        ctx: &BlockCtx,
        store: &mut dyn KvWrite,
        actor: &[u8],
    ) -> wasm::Result<()> {
        if ctx.chain_id != GUARDED_CHAIN {
            return Ok(());
        }
        let actor = encode_address(actor);
        let sudoers = sudoers(&*store)?.ok_or_else(|| {
            sdk::UNAUTHORIZED.wrap("Wasm deployment: no sudoers")
        })?;
        let is_member = sudoers
            .roles
            .iter()
            .any(|r| r.role == "wasm_deployer" && r.members.contains(&actor));
        if sudoers.root == actor || is_member {
            return Ok(());
        }
        Err(sdk::UNAUTHORIZED.wrap(format!(
            "Wasm deployment: address {actor} requires root or role \"wasm_deployer\""
        )))
    }

    fn execute(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        sender: &[u8],
        msg: &AnyMsg,
    ) -> wasm::Result<ExecResult> {
        validate_basic(msg)?;
        let signers = message_signers(msg).map_err(fees::Error::from)?;
        if signers.len() != 1 || signers[0] != sender {
            return Err(
                sdk::UNAUTHORIZED.wrap("contract doesn't have permission")
            );
        }
        let host = self.wasm_host()?;
        run_module(&host, ctx, store, gas, sender, msg)
    }

    fn query(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        query: &ChainQuery,
    ) -> wasm::Result<Vec<u8>> {
        if matches!(query, ChainQuery::Stargate { path, .. } if path == contract_query::SUDOERS)
        {
            return contract_query::sudoers(store, gas);
        }
        let mut modules = contract_query_modules::Query {
            host: &|| self.wasm_host(),
            ctx,
            store,
            gas,
        };
        if let Some(answer) =
            contract_query_modules::answer(&mut modules, query)?
        {
            return Ok(answer);
        }
        let store = GasKv::new(store, gas);
        let answer = match query {
            ChainQuery::Bank(BankQuery::Balance { address, denom }) => {
                let address = query_address(address)?;
                let amount = NativeBank.balance(&store, &address, denom)?;
                // Go panics here, after it paid for the read.
                validate_denom(denom).map_err(wasm::Error::Panic)?;
                amount_json(json_coin(&Coin::new(denom.clone(), amount)))
            }
            ChainQuery::Bank(BankQuery::Supply { denom }) => {
                if denom.is_empty() {
                    // Go panics here, before it reads.
                    return Err(wasm::Error::Panic("empty denom".into()));
                }
                let amount = NativeBank.supply(&store, denom)?;
                amount_json(json_coin(&Coin::new(denom.clone(), amount)))
            }
            ChainQuery::Bank(BankQuery::AllBalances { address }) => {
                let coins = all_balances(&store, &query_address(address)?)?;
                amount_json(coins.iter().map(json_coin).collect::<Vec<_>>())
            }
            ChainQuery::Stargate { path, data } => {
                return contract_query::answer(&store, path, data)?.ok_or_else(
                    || {
                        unsupported(format!(
                            "'{path}' path is not allowed from the contract"
                        ))
                    },
                )
            }
            ChainQuery::Custom { role, data } => {
                return custom_query::answer(&store, role, data)
            }
            other => return Err(unsupported(format!("{other:?}"))),
        };
        Ok(answer.into_bytes())
    }

    fn on_instantiate(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        contract: &[u8],
    ) -> wasm::Result<Vec<Event>> {
        let host = self.wasm_host()?;
        let (_, events) = register_alias(&host, ctx, store, gas, contract)?;
        Ok(events)
    }

    fn role_message(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        events: &mut Vec<Event>,
        role: &str,
        msg: &RawValue,
    ) -> wasm::Result<()> {
        if role == GOV {
            let host = self.wasm_host()?;
            return apply_gov_message(&host, ctx, store, gas, events, msg);
        }
        if role != MINT {
            return Err(sdk::UNKNOWN_REQUEST
                .wrap(format!("no native operations for role {role}")));
        }
        let host = self.wasm_host()?;
        apply_mint_message(&host, ctx, store, gas, events, msg)
    }

    fn role_effect(
        &self,
        ctx: &Ctx,
        signer: Option<&[u8]>,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        events: &mut Vec<Event>,
        role: &str,
        msg: &RawValue,
    ) -> wasm::Result<()> {
        // Without a signer the contract was called directly, on its grant.
        if let (TOKENFACTORY, Some(signer)) = (role, signer) {
            return apply_bank_message(signer, store, gas, events, msg);
        }
        let host = self.wasm_host()?;
        apply_role_effect(&host, ctx, signer, store, gas, events, role, msg)
    }
}

/// A single record of x/sudo: its namespace, then a zero key.
pub(crate) fn sudo_key(namespace: u8) -> Vec<u8> {
    store_key("sudo", &[&[namespace][..], &[0; 8]].concat())
}

/// The record in which x/upgrade names its contract.
pub(crate) fn upgrade_contract_key() -> Vec<u8> {
    store_key("upgrade", &[4])
}

fn query_address(text: &str) -> wasm::Result<Vec<u8>> {
    wasm::decode_address(text)
        .map_err(|_| sdk::INVALID_ADDRESS.wrap(text.to_string()))
}

/// The answer to a bank query. A contract sees the bytes, so they are Go's.
fn amount_json(amount: impl Serialize) -> String {
    #[derive(Serialize)]
    struct Amount<T> {
        amount: T,
    }
    go_json(&Amount { amount })
}

pub(crate) fn coins_json(coins: &[Coin]) -> Value {
    let coin =
        |c: &Coin| json!({ "denom": c.denom, "amount": c.amount.to_string() });
    coins.iter().map(coin).collect()
}

/// Every balance of an account, in the order of the denoms. It reads with one
/// iterator as Go does, because the contract pays for each step.
pub(crate) fn all_balances(
    store: &dyn KvRead,
    address: &[u8],
) -> wasm::Result<Vec<Coin>> {
    let corrupt = || wasm::Error::Store("corrupt balance".into());
    let start =
        store_key("bank", &[&[2, address.len() as u8], address].concat());
    // `start` holds a store name, so it has a byte below 0xFF to raise.
    let mut end = start.clone();
    while end.pop_if(|last| *last == 0xFF).is_some() {}
    if let Some(last) = end.last_mut() {
        *last += 1;
    }
    let mut coins = vec![];
    for record in store.range(Some(&start), Some(&end), false)? {
        let (key, amount) = record?;
        let denom = String::from_utf8(key[start.len()..].to_vec())
            .map_err(|_| corrupt())?;
        let amount = std::str::from_utf8(&amount)
            .ok()
            .and_then(|text| text.parse::<U256>().ok())
            .ok_or_else(corrupt)?;
        coins.push(Coin::new(denom, amount));
    }
    Ok(coins)
}

/// The answer a contract gets for a query that this chain does not have.
pub(crate) fn unsupported(kind: String) -> wasm::Error {
    wasm::Error::Abci {
        codespace: "undefined".into(),
        code: 1,
        message: format!("unsupported request: {kind}"),
        contexts: vec![],
        system: Some(Box::new(SystemError::UnsupportedRequest { kind })),
    }
}

#[cfg(test)]
mod tests {
    use nibiru_node_fees::TxGas;
    use nibiru_node_types::MemStore;
    use nibiru_std::proto::cosmos::bank::v1beta1::{MsgMultiSend, MsgSend};
    use prost::Message;

    use super::*;

    const CONTRACT: [u8; 32] = [7; 32];

    /// The refusal of a message that a contract sends.
    fn refused(type_url: &str, value: Vec<u8>) -> String {
        let ctx = BlockCtx::default();
        let msg = AnyMsg {
            type_url: type_url.into(),
            value,
        };
        let state = &mut MemStore::default();
        let gas = &mut TxGas::finite(1_000_000);
        NodeChain::default()
            .execute(&Ctx::new(&ctx), state, gas, &CONTRACT, &msg)
            .unwrap_err()
            .to_string()
    }

    /// Go validates a contract's message before it looks at the signer.
    #[test]
    fn messages_of_contracts_are_validated_first() {
        let send = |from: &[u8]| MsgSend {
            from_address: encode_address(from),
            to_address: encode_address(&[1; 20]),
            amount: vec![],
        };
        // The Wasm host drops zero coins, so nothing is left to send.
        let error = refused(MSG_SEND, send(&CONTRACT).encode_to_vec());
        assert!(error.contains("invalid coins"), "{error}");
        let error = refused(MSG_SEND, send(&[2; 20]).encode_to_vec());
        assert!(error.contains("invalid coins"), "{error}");
        let nobody = MsgMultiSend::default().encode_to_vec();
        let error = refused(MSG_MULTI_SEND, nobody);
        assert!(error.contains("no inputs to send transaction"), "{error}");
        let error = refused(MSG_ETHEREUM_TX, vec![]);
        assert!(!error.contains("permission"), "{error}");
        // A valid message of someone else.
        let coin = nibiru_std::proto::cosmos::base::v1beta1::Coin {
            denom: "unibi".into(),
            amount: "1".into(),
        };
        let mut other = send(&[2; 20]);
        other.amount = vec![coin];
        let error = refused(MSG_SEND, other.encode_to_vec());
        assert!(error.contains("doesn't have permission"), "{error}");
    }

    #[test]
    fn a_balance_of_an_invalid_denom_panics_like_go() {
        let ctx = BlockCtx::default();
        let query = |denom: &str| {
            let query = ChainQuery::Bank(BankQuery::Balance {
                address: encode_address(&CONTRACT),
                denom: denom.into(),
            });
            let state = &mut MemStore::default();
            let gas = &mut TxGas::finite(1_000_000);
            let answer =
                NodeChain::default().query(&Ctx::new(&ctx), state, gas, &query);
            assert!(gas.used() > 0, "the read is paid for");
            answer
        };
        let answer = query("unibi").unwrap();
        assert_eq!(answer, br#"{"amount":{"denom":"unibi","amount":"0"}}"#);
        for denom in ["", "x", "1abc"] {
            let error = query(denom).unwrap_err();
            assert!(matches!(error, wasm::Error::Panic(_)), "{error}");
        }
    }
}
