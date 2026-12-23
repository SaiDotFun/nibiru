//! The messages of `eth.evm.v1` that are not Ethereum transactions: the EVM's
//! parameters, and the EVM aliases of Wasm contracts (`wasm20_alias.go`).
//!
//! The registry of aliases is a contract that the parameters name.
// shortcut: `MsgWasm20TransferERC20` and `MsgWasm20ApproveERC20` are missing.
// Go charges the message for the state that its EVM call reads, so they need an
// `Sdb` with a gas meter.

use nibiru_node_ante::eth_chain_id;
use nibiru_node_evm::layout::{alias_key, EVM};
use nibiru_node_evm::{EVM_MODULE, EVM_READONLY};
use nibiru_node_fees::{
    self as fees, bech32_address, check_recipient, module_address, Accounts,
    Bank, GasKv, NativeBank,
};
use nibiru_node_store::{apply, store_key, Overlay};
use nibiru_node_tx::Int;
use nibiru_node_types::{AnyMsg, Event, ExecResult, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{self as wasm, keys, proto, Ctx, State, WasmHost};
use nibiru_std::proto::eth::evm::{
    MsgRegisterWasm20Alias, MsgRegisterWasm20AliasResponse,
};
use prost::Message;
use revm::primitives::{b256, hex, keccak256, Address, B256};

use crate::evm::params_key;
use crate::messages::{decode, nil_number, parse_address, proto_int};
use crate::modules::all_balances;
use crate::sudo::sudoers_of;

const REGISTRY: &str = "wasm-20-registry";
/// The only registry contract that the parameters may name.
const REGISTRY_CODE: B256 =
    b256!("4b941be3ed347f27c6c286be5b54c46d33bf838b419be0e2eea5dd6dedc353c5");
/// `vm.ActivateableEips` of the Go node's geth.
const EIPS: [i64; 12] = [
    1153, 1344, 1884, 2200, 2929, 3198, 3529, 3855, 3860, 4762, 5656, 6780,
];
const NOT_REGISTERED: &str = "Wasm address has no registered EVM alias";
const INVALID_REGISTRY: &str = "invalid Wasm alias registry";

/// The stored parameters. The generated type lacks the last two fields.
#[derive(Clone, PartialEq, Message)]
pub(crate) struct Params {
    #[prost(int64, repeated, tag = "4")]
    pub extra_eips: Vec<i64>,
    #[prost(string, repeated, tag = "8")]
    pub evm_channels: Vec<String>,
    #[prost(string, tag = "9")]
    pub create_funtoken_fee: String,
    #[prost(bytes = "vec", tag = "10")]
    pub canonical_wnibi: Vec<u8>,
    #[prost(message, repeated, tag = "11")]
    pub wasm_plugins: Vec<WasmPlugin>,
}

#[derive(Clone, PartialEq, Message)]
pub(crate) struct WasmPlugin {
    #[prost(string, tag = "1")]
    pub name: String,
    #[prost(string, tag = "2")]
    pub addr: String,
}

#[derive(Clone, PartialEq, Message)]
struct MsgUpdateParams {
    #[prost(string, tag = "1")]
    authority: String,
    #[prost(message, optional, tag = "2")]
    params: Option<Params>,
}

/// A message that passed `ValidateBasic`.
enum Call {
    RegisterAlias(Vec<u8>),
    UpdateParams(Box<Update>),
}

struct Update {
    /// As the message has it, and its bytes.
    authority: (String, Vec<u8>),
    /// As Go writes them.
    params: Params,
    /// `None` is Go's nil.
    fee: Option<Int>,
    plugins: Vec<(String, Vec<u8>)>,
}

fn undefined(text: impl Into<String>) -> wasm::Error {
    wasm::Error::undefined(text)
}

fn address(text: &str) -> wasm::Result<Vec<u8>> {
    parse_address(text, "nibi").map_err(undefined)
}

/// Refuses what Go's `ValidateBasic` refuses, and returns whether this module
/// has the message.
pub(crate) fn validate(msg: &AnyMsg) -> wasm::Result<bool> {
    Ok(parse(msg)?.is_some())
}

fn parse(msg: &AnyMsg) -> wasm::Result<Option<Call>> {
    Ok(Some(match msg.type_url.as_str() {
        "/eth.evm.v1.MsgRegisterWasm20Alias" => {
            let m: MsgRegisterWasm20Alias = decode(msg)?;
            address(&m.sender)?;
            let contract = address(&m.wasm_addr)
                .ok()
                .filter(|a| a.len() == 32)
                .ok_or_else(|| undefined("invalid Wasm contract address"))?;
            Call::RegisterAlias(contract)
        }
        "/eth.evm.v1.MsgUpdateParams" => {
            Call::UpdateParams(Box::new(update(msg)?))
        }
        _ => return Ok(None),
    }))
}

fn update(msg: &AnyMsg) -> wasm::Result<Update> {
    let m: MsgUpdateParams = decode(msg)?;
    let mut params = m.params.unwrap_or_default();
    let fee = proto_int(&params.create_funtoken_fee)?;
    let wnibi = match &params.canonical_wnibi[..] {
        [] => Address::ZERO,
        bytes => eip55(bytes).ok_or_else(|| {
            fees::sdk::tx_decode("invalid EVM address encoding")
        })?,
    };
    params.canonical_wnibi = wnibi.to_vec();

    let authority = address(&m.authority)
        .map_err(|e| e.wrap("invalid authority address"))?;
    let refused = |e: String| undefined(format!("ParamsError: {e}"));
    for (i, eip) in params.extra_eips.iter().enumerate() {
        if !EIPS.contains(eip) {
            return Err(refused(format!("EIP {eip} is not activateable")));
        }
        if params.extra_eips[..i].contains(eip) {
            return Err(refused(format!("found duplicate EIP: {eip}")));
        }
    }
    for channel in &params.evm_channels {
        if !is_channel(channel) {
            return Err(refused(format!(
                "invalid channel identifier {channel:?}"
            )));
        }
    }
    if wnibi.is_zero() {
        return Err(refused(
            "evm.Params.CanonicalWnibi cannot be the zero address".into(),
        ));
    }
    let mut plugins: Vec<(String, Vec<u8>)> = vec![];
    for WasmPlugin { name, addr } in &params.wasm_plugins {
        if name.is_empty() {
            return Err(refused("wasm plugin name cannot be empty".into()));
        }
        if plugins.iter().any(|(other, _)| other == name) {
            return Err(refused(format!("duplicate wasm plugin name: {name}")));
        }
        let addr = parse_address(addr, "nibi").map_err(|e| {
            refused(format!("invalid wasm plugin address for {name}: {e}"))
        })?;
        plugins.push((name.clone(), addr));
    }
    Ok(Update {
        authority: (m.authority, authority),
        params,
        fee,
        plugins,
    })
}

/// `EIP55Addr.Unmarshal`: the bytes, or their hex text.
fn eip55(bytes: &[u8]) -> Option<Address> {
    if bytes.len() == 20 {
        return Some(Address::from_slice(bytes));
    }
    let text = std::str::from_utf8(bytes).ok()?.trim();
    let digits = text
        .strip_prefix("0x")
        .or_else(|| text.strip_prefix("0X"))
        .unwrap_or(text);
    if digits.len() != 40 {
        return None;
    }
    let bytes: [u8; 20] = hex::decode(digits).ok()?.try_into().ok()?;
    Some(bytes.into())
}

/// `ChannelIdentifierValidator`.
fn is_channel(id: &str) -> bool {
    (8..=64).contains(&id.len())
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"._+-#[]<>".contains(&b))
}

/// Runs the message if it is one of this module. After an error the caller
/// drops the writes.
pub(crate) fn run(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    msg: &AnyMsg,
) -> wasm::Result<Option<ExecResult>> {
    let before = gas.used();
    let (data, events) = match parse(msg)? {
        None => return Ok(None),
        Some(Call::UpdateParams(update)) => {
            update.run(store, gas)?;
            (vec![], vec![])
        }
        Some(Call::RegisterAlias(contract)) => {
            let (alias, events) =
                register_alias(host, ctx, store, gas, &contract)?;
            let alias = alias.ok_or_else(|| undefined(NOT_REGISTERED))?;
            let response = MsgRegisterWasm20AliasResponse {
                alias: alias.to_string(),
            };
            (response.encode_to_vec(), events)
        }
    };
    Ok(Some(ExecResult {
        data,
        events,
        gas_used: gas.used() - before,
    }))
}

fn plugin_key(name: &str) -> Vec<u8> {
    store_key(EVM, &[b"\x09", name.as_bytes(), b"\0"].concat())
}

impl Update {
    /// `Keeper.UpdateParams`.
    fn run(
        &self,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
    ) -> wasm::Result<()> {
        // Go looks for the contract without gas.
        let sudo = store.get(&keys::x_contract("x/sudo"))?;
        let mut kv = GasKv::new(store, gas);
        let (text, authority) = &self.authority;
        let gov = bech32_address(&module_address("gov"));
        let sudoers = sudoers_of(&kv, sudo.as_deref())?;
        let actor = bech32_address(authority);
        let allowed = sudoers.is_some_and(|s| {
            s.root == actor
                || s.roles.iter().any(|r| {
                    r.role == "chain_params" && r.members.contains(&actor)
                })
        });
        if !allowed && *text != gov {
            return Err(undefined(format!(
                "invalid signing authority, expected governance account {gov} or x/sudo root/chain_params member. Sender was {text}"
            )));
        }
        let registry = self.plugins.iter().find(|(name, _)| name == REGISTRY);
        let registry = registry.map(|(_, addr)| &addr[..]);
        if let (None, Some(new)) = (kv.get(&plugin_key(REGISTRY))?, registry) {
            check_registry(&kv, new)?;
        }
        self.set(&mut kv, registry)
            .map_err(|e| e.wrap("failed to set params"))
    }

    /// `Keeper.SetParams`.
    fn set(&self, kv: &mut GasKv, registry: Option<&[u8]>) -> wasm::Result<()> {
        let fee = self.fee.as_ref().ok_or_else(nil_number)?;
        if fee.negative {
            return Err(undefined("createFuntokenFee cannot be negative"));
        }
        let current = kv.get(&plugin_key(REGISTRY))?;
        if current.is_some() && current.as_deref() != registry {
            return Err(undefined(
                "Wasm alias registry address cannot change after activation",
            ));
        }
        let old: Vec<_> = kv
            .range(
                Some(&store_key(EVM, &[9])),
                Some(&store_key(EVM, &[10])),
                false,
            )?
            .map(|record| record.map(|(key, _)| key))
            .collect::<Result<_, _>>()?;
        for key in old {
            if kv.has(&key)? {
                kv.delete(&key)?;
            }
        }
        for (name, addr) in &self.plugins {
            if name.contains('\0') {
                return Err(fees::sdk::panicked("a key with a zero").into());
            }
            kv.set(&plugin_key(name), addr)?;
        }
        let params = Params {
            create_funtoken_fee: fee.abs.to_string(),
            ..self.params.clone()
        };
        Ok(kv.set(&params_key(), &params.encode_to_vec())?)
    }
}

/// `validateNewAliasRegistry`.
fn check_registry(kv: &GasKv, registry: &[u8]) -> wasm::Result<()> {
    let refuse =
        |why: &str| Err(undefined(format!("{INVALID_REGISTRY}: {why}")));
    if registry.len() != 32 {
        return Err(undefined(INVALID_REGISTRY));
    }
    let corrupt = |e| wasm::Error::Store(format!("corrupt Wasm record: {e}"));
    let info = kv
        .get(&keys::contract(registry))?
        .map(|bytes| proto::ContractInfo::decode(&bytes[..]))
        .transpose()
        .map_err(corrupt)?;
    let Some(info) = info.filter(|info| info.admin.is_empty()) else {
        return refuse("expected a deployed registry with no migration admin");
    };
    let code = kv
        .get(&keys::code(info.code_id))?
        .map(|bytes| proto::CodeInfo::decode(&bytes[..]))
        .transpose()
        .map_err(corrupt)?;
    if code.is_none_or(|code| code.code_hash != REGISTRY_CODE[..]) {
        return refuse("unexpected registry code checksum");
    }
    Ok(())
}

/// `RegisterWasm20AliasForContract`: the alias that the contract has, or a new
/// one. `None` means that this chain has no registry.
pub(crate) fn register_alias(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    contract: &[u8],
) -> wasm::Result<(Option<Address>, Vec<Event>)> {
    // Go finds the registry without gas.
    let Some(registry) = store.get(&plugin_key(REGISTRY))? else {
        return Ok((None, vec![]));
    };
    if registry.len() != 32 {
        return Err(undefined(INVALID_REGISTRY));
    }
    let kv = GasKv::new(&mut *store, &mut *gas);
    if contract.len() != 32 || kv.get(&keys::contract(contract))?.is_none() {
        return Err(undefined(
            "alias registration requires a deployed Wasm contract",
        ));
    }
    if let Some(alias) = find_alias(&kv, &registry, contract)? {
        return Ok((Some(alias), vec![]));
    }
    let chain_id = eth_chain_id(&ctx.block.chain_id);
    let mut counter = 0;
    let alias = loop {
        kv.consume(100)?;
        let alias = derive_alias(chain_id, contract, counter);
        if is_free(&kv, &registry, alias)? {
            break alias;
        }
        counter += 1;
    };

    let bind = format!(
        r#"{{"bind":{{"wasm_addr":"{}","alias":"{}","counter":{counter}}}}}"#,
        hex::encode(contract),
        hex::encode(alias),
    );
    let mut events = vec![];
    let mut branch = Overlay::new(&*store as &dyn KvRead);
    let state = &mut State {
        store: &mut branch,
        gas: &mut *gas,
        events: &mut events,
    };
    host.sudo(ctx, state, &registry, bind.as_bytes())
        .map_err(|e| e.wrap("bind Wasm alias"))?;
    // With a nonce above zero the EVM creates no contract at this address.
    let mut kv = GasKv::new(&mut branch, gas);
    let mut account = Accounts::prepare(&mut kv, &alias[..])?;
    account.base_mut().sequence = 1;
    Accounts::set(&mut kv, &alias[..], &account)?;
    apply(branch.into_batch(), store)?;
    Ok((Some(alias), events))
}

/// `ResolveEVMAddr` of a contract.
fn find_alias(
    kv: &GasKv,
    registry: &[u8],
    contract: &[u8],
) -> wasm::Result<Option<Address>> {
    let record = kv.get(&alias_key(registry, 1, contract))?;
    let alias = match record.as_deref() {
        None | Some([]) => return Ok(None),
        // The counter follows the alias.
        Some(record) if record.len() == 28 => Address::from_slice(&record[..20]),
        Some(_) => return Err(undefined(INVALID_REGISTRY)),
    };
    let back = kv.get(&alias_key(registry, 2, &alias[..]))?;
    if alias.is_zero() || back.as_deref() != Some(contract) {
        return Err(undefined(INVALID_REGISTRY));
    }
    Ok(Some(alias))
}

fn derive_alias(chain_id: u64, contract: &[u8], counter: u64) -> Address {
    let preimage = [
        b"sai-wasm",
        &[0; 24][..],
        &chain_id.to_be_bytes(),
        contract,
        &counter.to_be_bytes(),
    ]
    .concat();
    Address::from_slice(&keccak256(preimage)[12..])
}

/// `aliasAvailable`: nothing on this chain uses the address yet. Go reads in
/// this order and stops at the first use, and the message pays for the reads.
fn is_free(kv: &GasKv, registry: &[u8], alias: Address) -> wasm::Result<bool> {
    let number = alias.into_word();
    let precompile = number[..30] == [0; 30]
        && matches!(
            u16::from_be_bytes([number[30], number[31]]),
            0..=9 | 0x100 | 0x800..=0x802
        );
    let addr = &alias[..];
    let slots = store_key(EVM, &[&[2], addr].concat());
    let end = [&slots[..], &[0xff; 33]].concat();
    Ok(!precompile
        && ![EVM_MODULE, EVM_READONLY].contains(&alias)
        && check_recipient(addr, "").is_ok()
        && Accounts::get(kv, addr)?.is_none()
        && all_balances(kv, addr)?.is_empty()
        && NativeBank.wei_balance(kv, addr)?.is_zero()
        && kv.get(&alias_key(registry, 2, addr))?.is_none()
        && kv.range(Some(&slots), Some(&end), false)?.next().is_none())
}

#[cfg(test)]
#[path = "evm_messages_test.rs"]
mod tests;
