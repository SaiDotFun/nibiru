//! Contract lifecycle: x/wasm/keeper/keeper.go.

use std::cell::RefCell;
use std::fs::{self, File};
use std::io::{self, Read};
use std::ops::Deref;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use cosmwasm_vm::{capabilities_from_csv, CacheOptions, Checksum, Size};
use nibiru_node_fees::{Account, Accounts, Bank, Coin, GasKv, TxGas};
use nibiru_node_store::{apply, Checkpoint, Overlay};
use nibiru_node_types::{
    AnyMsg, BlockCtx, Event, ExecResult, GasMeter, KvRead, KvWrite,
};
use prost::Message;
use serde_json::value::RawValue;

use crate::access::Policy;
use crate::error::{no_such_code, no_such_contract, sdk, wasm, Error, Result};
use crate::gas;
use crate::gojson::Bytes;
use crate::proto::{
    AbsoluteTxPosition, AccessConfig, AccessType, CodeInfo,
    ContractCodeHistoryEntry, ContractInfo, HistoryOperation, Params,
};
use crate::query::ChainQuery;
use crate::vm::{wrap_vm_error, Entry, VmCache};
use crate::wire::{self, Response};
use crate::{address, keys};

const CAPABILITIES: &str =
    "iterator,staking,stargate,cosmwasm_1_1,cosmwasm_1_2,cosmwasm_1_3,cosmwasm_1_4";
/// Memory limit of one contract. Consensus depends on it.
const CONTRACT_MEMORY_MIB: usize = 32;
/// The largest code, unpacked. The Go app sets this in place of x/wasm's
/// 800 KiB.
pub const MAX_WASM_SIZE: usize = 3 * 1024 * 1024;
const MAX_QUERY_DEPTH: u32 = 10;
const MODULE_ACCOUNT: &str = "wasm";

/// The rest of the node, as contracts and the host see it.
///
/// `store` is the caller's branch. Methods that also take `gas` get a store
/// that does not charge. The others get one that charges the SDK's store
/// prices. Returned events are recorded in order.
pub trait Chain: Send + Sync {
    fn bank(&self) -> &dyn Bank;

    /// Fails if a denom may not be sent or `to` may not receive coins.
    fn check_transfer(
        &self,
        store: &mut dyn KvWrite,
        to: &[u8],
        coins: &[Coin],
    ) -> Result<()>;

    /// Fails if `actor` may not store or migrate code on this chain.
    fn check_deployer(
        &self,
        ctx: &BlockCtx,
        store: &mut dyn KvWrite,
        actor: &[u8],
    ) -> Result<()>;

    /// Runs a message of another module for a contract. It must fail unless
    /// `sender` is the message's only signer, and must refuse the messages
    /// contracts may not send (Ethereum transactions, authz).
    /// `ExecResult::data` is the encoded response message.
    fn execute(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        sender: &[u8],
        msg: &AnyMsg,
    ) -> Result<ExecResult>;

    /// Answers a contract's query to another module with the response JSON.
    fn query(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        query: &ChainQuery,
    ) -> Result<Vec<u8>>;

    /// Runs after a contract's records exist and before its messages.
    fn on_instantiate(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        contract: &[u8],
    ) -> Result<Vec<Event>>;

    /// Applies a native operation from the contract registered for `role`
    /// during [`WasmHost::execute_callback`]. Events count even on failure.
    fn role_message(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        events: &mut Vec<Event>,
        role: &str,
        msg: &RawValue,
    ) -> Result<()>;

    /// Applies a native operation from the contract registered for `role` in
    /// any other call.
    fn role_effect(
        &self,
        ctx: &Ctx,
        caller: RoleCaller,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        events: &mut Vec<Event>,
        role: &str,
        msg: &RawValue,
    ) -> Result<()>;
}

/// The running call of a contract with a role.
#[derive(Clone, Copy)]
pub struct RoleCaller<'a> {
    pub contract: &'a [u8],
    /// Who signed the call of exactly this contract. `None` when another
    /// contract made the call.
    pub signer: Option<&'a [u8]>,
    /// The module made the call, with [`WasmHost::call_role`], and not a
    /// `MsgExecuteContract`.
    pub from_module: bool,
}

/// Where a call runs.
#[derive(Clone)]
pub struct Ctx<'a> {
    pub block: &'a BlockCtx,
    /// Position of the transaction in its block. `None` in block hooks.
    pub tx_index: Option<u32>,
    /// Gas used by the block's earlier transactions, which orders the
    /// contract indexes within a block.
    pub block_gas: u64,
    pub(crate) policy: Policy,
    pub(crate) query_depth: u32,
    pub(crate) callback: Option<&'a Callback<'a>>,
    pub(crate) role_call: Option<&'a RoleCall<'a>>,
    /// Who signed the call of the running contract. Whatever that contract
    /// starts has no signer, not even a call back to itself.
    pub(crate) signer: Option<&'a [u8]>,
    /// A running contract started this.
    pub(crate) nested: bool,
}

/// A call whose native events are kept apart from the Wasm events.
pub(crate) struct RoleCall<'a> {
    pub contract: &'a [u8],
    pub events: RefCell<Vec<Event>>,
}

pub(crate) struct Callback<'a> {
    pub role: &'a str,
    pub contract: Vec<u8>,
    pub sender: &'a [u8],
    pub events: RefCell<Vec<Event>>,
}

impl<'a> Ctx<'a> {
    pub fn new(block: &'a BlockCtx) -> Self {
        Self {
            block,
            tx_index: None,
            block_gas: 0,
            policy: Policy::Default,
            query_depth: 0,
            callback: None,
            role_call: None,
            signer: None,
            nested: false,
        }
    }

    /// The sender that [`WasmHost::execute_callback`] was given.
    pub fn callback_sender(&self) -> Option<&'a [u8]> {
        self.callback.map(|call| call.sender)
    }

    /// For what the running contract starts.
    pub(crate) fn nested(&self) -> Self {
        Self {
            signer: None,
            nested: true,
            ..self.clone()
        }
    }

    /// For a `MsgExecuteContract` of `sender`, who signed only if no contract
    /// sent the message.
    pub(crate) fn signed_by(&self, sender: &'a [u8]) -> Self {
        Self {
            signer: (!self.nested).then_some(sender),
            ..self.clone()
        }
    }

    fn with_policy(&self, policy: Policy) -> Self {
        Self {
            policy,
            ..self.clone()
        }
    }

    fn position(&self) -> AbsoluteTxPosition {
        AbsoluteTxPosition {
            block_height: self.block.height,
            tx_index: self.block_gas,
        }
    }

    pub(crate) fn env(&self, contract: &[u8]) -> Result<wire::Env<'a>> {
        if self.block.time_unix_nanos < 1 {
            return Err(Error::Panic("block time must be positive".into()));
        }
        Ok(wire::Env {
            block: wire::BlockInfo {
                height: self.block.height,
                time: self.block.time_unix_nanos.to_string(),
                chain_id: &self.block.chain_id,
            },
            transaction: self
                .tx_index
                .map(|index| wire::TransactionInfo { index }),
            contract: wire::ContractAddress {
                address: address::encode(contract),
            },
        })
    }
}

/// A store that can undo writes. Nested sub-messages mark a place in one overlay.
/// An overlay per level would slow every read.
pub trait Branch: KvWrite {
    fn checkpoint(&mut self) -> Checkpoint;
    fn commit(&mut self, at: Checkpoint);
    fn revert(&mut self, at: Checkpoint);
}

impl<P: Deref<Target: KvRead>> Branch for Overlay<P> {
    fn checkpoint(&mut self) -> Checkpoint {
        Overlay::checkpoint(self)
    }
    fn commit(&mut self, at: Checkpoint) {
        Overlay::commit(self, at)
    }
    fn revert(&mut self, at: Checkpoint) {
        Overlay::revert(self, at)
    }
}

/// What a call may change. On an error the caller discards the store's writes
/// and the events, and keeps the gas.
pub struct State<'a> {
    pub store: &'a mut dyn Branch,
    pub gas: &'a mut dyn GasMeter,
    pub events: &'a mut Vec<Event>,
}

impl State<'_> {
    pub(crate) fn kv(&mut self) -> GasKv<'_> {
        GasKv::new(self.store, self.gas)
    }

    pub(crate) fn emit(&mut self, kind: &str, attributes: &[(&str, &str)]) {
        self.events.push(Event {
            kind: kind.into(),
            attributes: attributes
                .iter()
                .map(|(k, v)| (k.to_string(), v.to_string()))
                .collect(),
        });
    }

    fn read<M: Message + Default>(&mut self, key: &[u8]) -> Result<Option<M>> {
        self.kv().get(key)?.map(|bytes| decode(&bytes)).transpose()
    }
}

fn decode<M: Message + Default>(bytes: &[u8]) -> Result<M> {
    M::decode(bytes)
        .map_err(|e| Error::Store(format!("corrupt wasm record: {e}")))
}

pub struct Config {
    /// Holds contract code and compiled modules. Only the node may write it.
    pub dir: PathBuf,
    /// Must stay well above the size of the largest compiled module. Use 100,
    /// the Go node's default.
    pub memory_cache_mib: usize,
    /// Governance account, which may change any contract.
    pub authority: String,
}

pub struct WasmHost {
    pub(crate) cache: VmCache,
    /// Where the VM cache keeps `{checksum}.wasm`.
    code_dir: PathBuf,
    pub(crate) chain: Arc<dyn Chain>,
    pub(crate) authority: String,
}

pub(crate) enum AddressKind<'a> {
    Classic,
    Predictable { salt: &'a [u8], fix_msg: bool },
}

pub(crate) struct Instantiate<'a> {
    pub code_id: u64,
    pub creator: &'a [u8],
    /// Empty for none.
    pub admin: &'a str,
    pub msg: &'a [u8],
    pub label: &'a str,
    pub funds: &'a [Coin],
    pub address: AddressKind<'a>,
}

impl WasmHost {
    pub fn new(config: Config, chain: Arc<dyn Chain>) -> Result<Self> {
        let code_dir = config.dir.join("state/wasm");
        let options = CacheOptions::new(
            config.dir.clone(),
            capabilities_from_csv(CAPABILITIES),
            Size::mebi(config.memory_cache_mib),
            Size::mebi(CONTRACT_MEMORY_MIB),
        );
        // Safety: the directory belongs to the node, as `Config::dir` requires.
        let cache = unsafe { VmCache::new(options) }
            .map_err(|e| Error::Store(e.to_string()))?;
        for dir in [&code_dir, &config.dir.join("state"), &config.dir] {
            sync(dir)?;
        }
        Ok(Self {
            cache,
            code_dir,
            chain,
            authority: config.authority,
        })
    }

    /// Loads the pinned contracts into memory after a start.
    pub fn load_pinned(&self, store: &dyn KvRead) -> Result<()> {
        let prefix = keys::pinned_prefix();
        let end = keys::prefix_end(&prefix);
        for row in store.range(Some(&prefix), Some(&end), false)? {
            let (key, _) = row?;
            let id = key[prefix.len()..]
                .try_into()
                .map_err(|_| Error::Store("corrupt pinned code index".into()))?;
            let id = u64::from_be_bytes(id);
            let info = store
                .get(&keys::code(id))?
                .ok_or_else(|| no_such_code(id))?;
            self.pin(&decode::<CodeInfo>(&info)?.code_hash)?;
        }
        Ok(())
    }

    /// Adds code that the chain already accepted, for state sync and import.
    /// The caller compares the checksum with its records.
    pub fn restore_code(&self, wasm: &[u8]) -> Result<Vec<u8>> {
        self.save_code(wasm, false)
    }

    /// The Wasm bytes of stored code, for queries, export and snapshots. It
    /// checks them against `code_hash`.
    pub fn code(&self, code_hash: &[u8]) -> Result<Vec<u8>> {
        Checksum::try_from(code_hash)
            .and_then(|checksum| self.cache.load_wasm(&checksum))
            .map_err(|e| Error::Store(e.to_string()))
    }

    /// Compiles and saves code. It is on disk when this returns, so committed
    /// state never names a file that a power loss can take away.
    fn save_code(&self, wasm: &[u8], check: bool) -> Result<Vec<u8>> {
        let name = format!("{}.wasm", Checksum::generate(wasm).to_hex());
        let path = self.code_dir.join(name);
        // Saving truncates the file first, which is unsafe for code in use.
        let saved = fs::read(&path).is_ok_and(|file| file == wasm);
        let checksum = self
            .cache
            .store_code(wasm, check, !saved)
            .map_err(|e| wrap_vm_error(&wasm::CREATE_FAILED, e))?;
        sync(&path)?;
        sync(&self.code_dir)?;
        Ok(checksum.into())
    }

    fn pin(&self, code_hash: &[u8]) -> Result<()> {
        Checksum::try_from(code_hash)
            .and_then(|checksum| self.cache.pin(&checksum))
            .map_err(|e| wrap_vm_error(&wasm::PIN_FAILED, e))
    }

    fn has_ibc_entry_points(&self, code_hash: &[u8]) -> Result<bool> {
        Checksum::try_from(code_hash)
            .and_then(|checksum| self.cache.analyze(&checksum))
            .map(|report| report.has_ibc_entry_points)
            .map_err(|e| wrap_vm_error(&wasm::MIGRATION_FAILED, e))
    }

    // Records

    pub(crate) fn params(&self, state: &mut State) -> Result<Params> {
        Ok(state.read(&keys::params())?.unwrap_or_default())
    }

    pub(crate) fn code_info(
        &self,
        state: &mut State,
        id: u64,
    ) -> Result<Option<CodeInfo>> {
        state.read(&keys::code(id))
    }

    pub(crate) fn contract_info(
        &self,
        state: &mut State,
        contract: &[u8],
    ) -> Result<Option<ContractInfo>> {
        state.read(&keys::contract(contract))
    }

    fn set_contract_info(
        &self,
        state: &mut State,
        contract: &[u8],
        info: &ContractInfo,
    ) -> Result<()> {
        Ok(state
            .kv()
            .set(&keys::contract(contract), &info.encode_to_vec())?)
    }

    fn contract_and_code(
        &self,
        state: &mut State,
        contract: &[u8],
    ) -> Result<(ContractInfo, CodeInfo)> {
        let info = self
            .contract_info(state, contract)?
            .ok_or_else(|| no_such_contract(&address::encode(contract)))?;
        let code = self
            .code_info(state, info.code_id)?
            .ok_or_else(|| no_such_code(info.code_id))?;
        Ok((info, code))
    }

    pub(crate) fn is_pinned(
        &self,
        state: &mut State,
        code_id: u64,
    ) -> Result<bool> {
        Ok(state.kv().has(&keys::pinned(code_id))?)
    }

    /// Charges for loading a contract.
    fn charge_instance(&self, state: &mut State, code_id: u64) -> Result<()> {
        let pinned = self.is_pinned(state, code_id)?;
        Ok(state.gas.consume(gas::instance(pinned))?)
    }

    fn next_id(&self, state: &mut State, key: &[u8]) -> Result<u64> {
        let mut kv = state.kv();
        let id = match kv.get(key)? {
            None => 1,
            Some(bytes) => u64::from_be_bytes(
                bytes
                    .try_into()
                    .map_err(|_| Error::Store("corrupt wasm sequence".into()))?,
            ),
        };
        kv.set(key, &(id + 1).to_be_bytes())?;
        Ok(id)
    }

    /// The contract registered for a protocol role.
    pub fn role_contract(
        &self,
        state: &mut State,
        role: &str,
    ) -> Result<Option<Vec<u8>>> {
        Ok(state.kv().get(&keys::x_contract(role))?)
    }

    fn has_role(&self, state: &mut State, contract: &[u8]) -> Result<bool> {
        let role = state.kv().get(&keys::x_role(contract))?;
        Ok(role.is_some_and(|role| !role.is_empty()))
    }

    fn last_history(
        &self,
        state: &mut State,
        contract: &[u8],
    ) -> Result<Option<(u64, ContractCodeHistoryEntry)>> {
        let prefix = keys::history(contract);
        let end = keys::prefix_end(&prefix);
        let kv = state.kv();
        for row in kv.range(Some(&prefix), Some(&end), true)? {
            let (key, value) = row?;
            // A longer address can share this prefix.
            if let Ok(position) = key[prefix.len()..].try_into() {
                return Ok(Some((
                    u64::from_be_bytes(position),
                    decode(&value)?,
                )));
            }
        }
        Ok(None)
    }

    fn append_history(
        &self,
        state: &mut State,
        contract: &[u8],
        entry: &ContractCodeHistoryEntry,
    ) -> Result<()> {
        let last = self
            .last_history(state, contract)?
            .map_or(0, |(position, _)| position);
        let mut key = keys::history(contract);
        key.extend((last + 1).to_be_bytes());
        Ok(state.kv().set(&key, &entry.encode_to_vec())?)
    }

    // Code

    fn check_deployer(
        &self,
        ctx: &Ctx,
        state: &mut State,
        actor: &[u8],
        policy: Policy,
    ) -> Result<()> {
        if policy == Policy::Gov {
            return Ok(());
        }
        self.chain.check_deployer(ctx.block, &mut state.kv(), actor)
    }

    pub(crate) fn store_code(
        &self,
        ctx: &Ctx,
        state: &mut State,
        creator: &[u8],
        code: &[u8],
        access: Option<AccessConfig>,
        policy: Policy,
    ) -> Result<(u64, Vec<u8>)> {
        self.check_deployer(ctx, state, creator, policy)?;
        let default = self
            .params(state)?
            .instantiate_default_permission()
            .with(creator)?;
        let access = access.unwrap_or_else(|| default.clone());
        let upload = self.params(state)?.code_upload_access;
        if policy != Policy::Gov
            && !(upload.allows(creator)? && access.is_subset(&default))
        {
            return Err(sdk::UNAUTHORIZED.wrap("can not create code"));
        }

        let unpacked;
        let mut code = code;
        if code.starts_with(b"\x1F\x8B\x08") {
            state.gas.consume(gas::uncompress(code.len()))?;
            unpacked = gunzip(code).map_err(|e| {
                wasm::CREATE_FAILED.wrap(format!("uncompress wasm archive: {e}"))
            })?;
            code = &unpacked;
        }
        state.gas.consume(gas::compile(code.len()))?;
        let checksum = self.save_code(code, true)?;
        let id = self.next_id(state, &keys::last_code_id())?;
        self.set_code_info(
            state,
            id,
            &CodeInfo {
                code_hash: checksum.clone(),
                creator: address::encode(creator),
                instantiate_config: access,
            },
        )?;
        state.emit(
            "store_code",
            &[
                ("code_checksum", &hex::encode(&checksum)),
                ("code_id", &id.to_string()),
            ],
        );
        Ok((id, checksum))
    }

    fn set_code_info(
        &self,
        state: &mut State,
        id: u64,
        info: &CodeInfo,
    ) -> Result<()> {
        Ok(state.kv().set(&keys::code(id), &info.encode_to_vec())?)
    }

    pub(crate) fn pin_code(&self, state: &mut State, id: u64) -> Result<()> {
        let info = self.code_info(state, id)?.ok_or_else(|| no_such_code(id))?;
        self.pin(&info.code_hash)?;
        state.kv().set(&keys::pinned(id), &[1])?;
        state.emit("pin_code", &[("code_id", &id.to_string())]);
        Ok(())
    }

    pub(crate) fn unpin_code(&self, state: &mut State, id: u64) -> Result<()> {
        let info = self.code_info(state, id)?.ok_or_else(|| no_such_code(id))?;
        Checksum::try_from(info.code_hash.as_slice())
            .and_then(|checksum| self.cache.unpin(&checksum))
            .map_err(|e| wrap_vm_error(&wasm::UNPIN_FAILED, e))?;
        state.kv().delete(&keys::pinned(id))?;
        state.emit("unpin_code", &[("code_id", &id.to_string())]);
        Ok(())
    }

    pub(crate) fn set_access_config(
        &self,
        state: &mut State,
        id: u64,
        caller: &[u8],
        config: AccessConfig,
        policy: Policy,
    ) -> Result<()> {
        let mut info =
            self.code_info(state, id)?.ok_or_else(|| no_such_code(id))?;
        let default = self.params(state)?.instantiate_default_permission();
        if !policy.can_modify(&info.creator, caller)
            || policy != Policy::Gov && !config.is_permission_subset(default)
        {
            return Err(
                sdk::UNAUTHORIZED.wrap("can not modify code access config")
            );
        }
        info.instantiate_config = config;
        self.set_code_info(state, id, &info)?;
        let config = &info.instantiate_config;
        let id = id.to_string();
        let addresses = config.addresses.join(",");
        let mut attributes = vec![
            ("code_permission", config.permission().name()),
            ("code_id", &id),
        ];
        if config.permission() == AccessType::AnyOfAddresses
            && !addresses.is_empty()
        {
            attributes.push(("authorized_addresses", &addresses));
        }
        state.emit("update_code_access_config", &attributes);
        Ok(())
    }

    // Coins

    /// Moves coins into a contract. Only `message` events are dropped.
    fn transfer(
        &self,
        state: &mut State,
        from: &[u8],
        to: &[u8],
        coins: &[Coin],
    ) -> Result<()> {
        if coins.iter().all(|coin| coin.amount.is_zero()) {
            return Ok(());
        }
        self.chain.check_transfer(&mut state.kv(), to, coins)?;
        let events = self.chain.bank().send(&mut state.kv(), from, to, coins)?;
        state
            .events
            .extend(events.into_iter().filter(|e| e.kind != "message"));
        Ok(())
    }

    /// Burns through the module account, which leaves a transfer in the events.
    pub(crate) fn burn(
        &self,
        state: &mut State,
        from: &[u8],
        coins: &[Coin],
    ) -> Result<()> {
        let bank = self.chain.bank();
        let mut kv = state.kv();
        let module =
            Accounts::ensure_module(&mut kv, MODULE_ACCOUNT, &["burner"])?;
        let sent = bank
            .send(&mut kv, from, &module, coins)
            .map_err(|e| Error::from(e).wrap("transfer to module"))?;
        // Go looks the account up again, which costs gas.
        Accounts::ensure_module(&mut kv, MODULE_ACCOUNT, &["burner"])?;
        let burned = bank
            .burn(&mut kv, &module, coins)
            .map_err(|e| Error::from(e).wrap("burn coins"))?;
        state.events.extend(sent);
        state.events.extend(burned);
        Ok(())
    }

    /// Makes sure the new contract's address has an account of its own.
    fn claim_account(&self, state: &mut State, addr: &[u8]) -> Result<()> {
        let Some(account) = Accounts::get(&state.kv(), addr)? else {
            Accounts::create(&mut state.kv(), addr)?;
            return Ok(());
        };
        let base = account.base();
        let unused = base.sequence == 0 && base.pub_key.is_none();
        if !unused || !matches!(account, Account::Base(_)) {
            return Err(wasm::ACCOUNT_EXISTS
                .wrap("address is claimed by external account"));
        }
        Ok(())
    }

    // Contracts

    pub(crate) fn instantiate(
        &self,
        ctx: &Ctx,
        state: &mut State,
        call: Instantiate,
        policy: Policy,
    ) -> Result<(Vec<u8>, Option<Vec<u8>>)> {
        let Instantiate {
            code_id,
            creator,
            msg,
            ..
        } = call;
        wire::validate_contract_json(msg)?;
        self.charge_instance(state, code_id)?;
        let code = self
            .code_info(state, code_id)?
            .ok_or_else(|| no_such_code(code_id))?;
        if !policy.can_instantiate(&code.instantiate_config, creator)? {
            return Err(sdk::UNAUTHORIZED.wrap("can not instantiate"));
        }
        let contract = match call.address {
            AddressKind::Classic => {
                let id = self.next_id(state, &keys::last_contract_id())?;
                keys::classic_address(code_id, id)
            }
            AddressKind::Predictable { salt, fix_msg } => {
                keys::predictable_address(
                    &code.code_hash,
                    creator,
                    salt,
                    if fix_msg { msg } else { &[] },
                )
            }
        };
        if state.kv().has(&keys::contract(&contract))? {
            return Err(wasm::DUPLICATE.wrap(
                "contract address already exists, try a different combination of \
                 creator, checksum and salt",
            ));
        }
        self.claim_account(state, &contract)?;
        self.transfer(state, creator, &contract, call.funds)?;

        let info = message_info(creator, call.funds);
        let response = self
            .call::<Response>(
                ctx,
                state,
                &contract,
                &code.code_hash,
                Entry::Instantiate { info: &info },
                msg,
            )?
            .map_err(|e| wasm::INSTANTIATE_FAILED.wrap(e))?;

        let created = ctx.position();
        let info = ContractInfo {
            code_id,
            creator: address::encode(creator),
            admin: call.admin.into(),
            label: call.label.into(),
            created: Some(created.clone()),
            ..Default::default()
        };
        // The records come before the messages, which may call the contract.
        state
            .kv()
            .set(&keys::by_code(code_id, &created, &contract), &[])?;
        state
            .kv()
            .set(&keys::by_creator(creator, &created, &contract), &[])?;
        let entry = ContractCodeHistoryEntry {
            operation: HistoryOperation::Init as i32,
            code_id,
            updated: Some(created),
            msg: msg.to_vec(),
        };
        self.append_history(state, &contract, &entry)?;
        self.set_contract_info(state, &contract, &info)?;
        let events = self
            .chain
            .on_instantiate(ctx, state.store, state.gas, &contract)
            .map_err(|e| e.wrap("register Wasm alias"))?;
        state.events.extend(events);

        state.emit(
            "instantiate",
            &[
                ("_contract_address", &address::encode(&contract)),
                ("code_id", &code_id.to_string()),
            ],
        );
        let ctx = ctx.with_policy(policy.for_instantiate_messages());
        let data = self.handle_response(&ctx, state, &contract, response)?;
        Ok((contract, data))
    }

    pub fn execute(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        caller: &[u8],
        msg: &[u8],
        funds: &[Coin],
    ) -> Result<Option<Vec<u8>>> {
        wire::validate_contract_json(msg)?;
        let (info, code) = self.contract_and_code(state, contract)?;
        self.charge_instance(state, info.code_id)?;
        self.transfer(state, caller, contract, funds)?;
        let info = message_info(caller, funds);
        let entry = Entry::Execute { info: &info };
        self.enter(ctx, state, contract, &code, entry, msg)
    }

    /// Runs the contract's privileged entry point. The caller decides who may.
    pub fn sudo(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        msg: &[u8],
    ) -> Result<Option<Vec<u8>>> {
        wire::validate_contract_json(msg)?;
        let (info, code) = self.contract_and_code(state, contract)?;
        self.charge_instance(state, info.code_id)?;
        self.enter(ctx, state, contract, &code, Entry::Sudo, msg)
    }

    /// Runs `sudo`, or `execute` for a `signer` the caller has checked, of a
    /// contract with a role. Returns the data, and apart from `state.events`
    /// the events of the contract's native operations.
    pub fn call_role(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        signer: Option<&[u8]>,
        msg: &[u8],
    ) -> Result<(Option<Vec<u8>>, Vec<Event>)> {
        let call = RoleCall {
            contract,
            events: RefCell::default(),
        };
        let ctx = &Ctx {
            role_call: Some(&call),
            signer,
            nested: signer.is_none() && ctx.nested,
            ..ctx.clone()
        };
        let data = match signer {
            Some(signer) => {
                self.execute(ctx, state, contract, signer, msg, &[])?
            }
            None => self.sudo(ctx, state, contract, msg)?,
        };
        Ok((data, call.events.take()))
    }

    pub(crate) fn reply(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        reply: &wire::Reply,
    ) -> Result<Option<Vec<u8>>> {
        let (_, code) = self.contract_and_code(state, contract)?;
        state.gas.consume(gas::reply(reply))?;
        let msg = wire::to_json(reply);
        self.enter(ctx, state, contract, &code, Entry::Reply, &msg)
    }

    fn enter(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        code: &CodeInfo,
        entry: Entry,
        msg: &[u8],
    ) -> Result<Option<Vec<u8>>> {
        let event = entry.event();
        let response = self
            .call::<Response>(ctx, state, contract, &code.code_hash, entry, msg)?
            .map_err(|e| wasm::EXECUTE_FAILED.wrap(e))?;
        state.emit(event, &[("_contract_address", &address::encode(contract))]);
        self.handle_response(ctx, state, contract, response)
    }

    #[allow(clippy::too_many_arguments)]
    pub(crate) fn migrate(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        caller: &[u8],
        code_id: u64,
        msg: &[u8],
        policy: Policy,
    ) -> Result<Option<Vec<u8>>> {
        wire::validate_contract_json(msg)?;
        self.check_deployer(ctx, state, caller, policy)?;
        if self.has_role(state, contract)? {
            return Err(sdk::UNAUTHORIZED
                .wrap("contract code changes require a software upgrade"));
        }
        self.charge_instance(state, code_id)?;
        let mut info = self
            .contract_info(state, contract)?
            .ok_or_else(|| sdk::INVALID_REQUEST.wrap("unknown contract"))?;
        if !policy.can_modify(&info.admin, caller) {
            return Err(sdk::UNAUTHORIZED.wrap("can not migrate"));
        }
        let code = self
            .code_info(state, code_id)?
            .ok_or_else(|| sdk::INVALID_REQUEST.wrap("unknown code"))?;
        if !policy.can_instantiate(&code.instantiate_config, caller)? {
            return Err(sdk::UNAUTHORIZED.wrap("to use new code"));
        }
        let has_ibc = self.has_ibc_entry_points(&code.code_hash)?;
        if !has_ibc && !info.ibc_port_id.is_empty() {
            return Err(wasm::MIGRATION_FAILED.wrap("requires ibc callbacks"));
        }

        let response = self
            .call::<Response>(
                ctx,
                state,
                contract,
                &code.code_hash,
                Entry::Migrate,
                msg,
            )?
            .map_err(|e| wasm::MIGRATION_FAILED.wrap(e))?;

        let (_, last) = self
            .last_history(state, contract)?
            .ok_or_else(|| Error::Panic("contract has no history".into()))?;
        let last_updated = last.updated.unwrap_or_default();
        state.kv().delete(&keys::by_code(
            last.code_id,
            &last_updated,
            contract,
        ))?;
        let updated = ctx.position();
        let entry = ContractCodeHistoryEntry {
            operation: HistoryOperation::Migrate as i32,
            code_id,
            updated: Some(updated.clone()),
            msg: msg.to_vec(),
        };
        self.append_history(state, contract, &entry)?;
        state
            .kv()
            .set(&keys::by_code(code_id, &updated, contract), &[])?;
        info.code_id = code_id;
        self.set_contract_info(state, contract, &info)?;
        state.emit(
            "migrate",
            &[
                ("code_id", &code_id.to_string()),
                ("_contract_address", &address::encode(contract)),
            ],
        );
        let ctx = ctx.with_policy(policy.for_migrate_messages());
        self.handle_response(&ctx, state, contract, response)
    }

    /// Changes a contract's admin or label if the caller may.
    fn update_contract(
        &self,
        state: &mut State,
        contract: &[u8],
        caller: &[u8],
        policy: Policy,
        change: impl FnOnce(&mut ContractInfo),
    ) -> Result<()> {
        let mut info = self
            .contract_info(state, contract)?
            .ok_or_else(|| sdk::INVALID_REQUEST.wrap("unknown contract"))?;
        if !policy.can_modify(&info.admin, caller) {
            return Err(sdk::UNAUTHORIZED.wrap("can not modify contract"));
        }
        change(&mut info);
        self.set_contract_info(state, contract, &info)
    }

    /// An empty `admin` removes it.
    pub(crate) fn set_admin(
        &self,
        state: &mut State,
        contract: &[u8],
        caller: &[u8],
        admin: &str,
        policy: Policy,
    ) -> Result<()> {
        if self.has_role(state, contract)? {
            return Err(sdk::UNAUTHORIZED
                .wrap("contract admin changes require a software upgrade"));
        }
        self.update_contract(state, contract, caller, policy, |info| {
            info.admin = admin.into()
        })?;
        state.emit(
            "update_contract_admin",
            &[
                ("_contract_address", &address::encode(contract)),
                ("new_admin_address", admin),
            ],
        );
        Ok(())
    }

    pub(crate) fn set_label(
        &self,
        state: &mut State,
        contract: &[u8],
        caller: &[u8],
        label: &str,
        policy: Policy,
    ) -> Result<()> {
        self.update_contract(state, contract, caller, policy, |info| {
            info.label = label.into()
        })?;
        state.emit(
            "update_contract_label",
            &[
                ("_contract_address", &address::encode(contract)),
                ("new_label", label),
            ],
        );
        Ok(())
    }

    // Queries

    pub fn query_smart(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        msg: &[u8],
    ) -> Result<Vec<u8>> {
        wire::validate_contract_json(msg)?;
        let query_depth = ctx.query_depth + 1;
        if query_depth > MAX_QUERY_DEPTH {
            return Err(wasm::QUERY_STACK.error());
        }
        let ctx = Ctx {
            query_depth,
            ..ctx.clone()
        };
        self.query_entry(&ctx, state, contract, msg, false)
    }

    /// Queries a contract registered for a role. It may not call back into the
    /// chain, and so takes no frame of the caller's query stack.
    pub fn query_role_contract(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        msg: &[u8],
    ) -> Result<Vec<u8>> {
        if !self.has_role(state, contract)? {
            return Err(
                sdk::INVALID_REQUEST.wrap("expected an active fixed contract")
            );
        }
        wire::validate_contract_json(msg)?;
        self.query_entry(ctx, state, contract, msg, true)
    }

    fn query_entry(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        msg: &[u8],
        local: bool,
    ) -> Result<Vec<u8>> {
        let (info, code) = self.contract_and_code(state, contract)?;
        self.charge_instance(state, info.code_id)?;
        let entry = Entry::Query { local };
        self.call::<Bytes>(ctx, state, contract, &code.code_hash, entry, msg)?
            .map(|data| data.unwrap_or_default().0)
            .map_err(|e| wasm::QUERY_FAILED.wrap(e))
    }

    /// Runs a block callback of the contract registered for `role`, whose
    /// custom messages reach [`Chain::role_message`]. Only the events of those
    /// messages are returned. The gas is separate from the caller's, and is
    /// returned on failure too. Nothing is written on failure.
    pub fn execute_callback(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        role: &str,
        sender: &[u8],
        msg: &[u8],
        gas_limit: u64,
    ) -> (u64, Result<Vec<Event>>) {
        let mut gas = TxGas::finite(gas_limit);
        let mut branch = Overlay::new(&*store as &dyn KvRead);
        let state = &mut State {
            store: &mut branch,
            gas: &mut gas,
            events: &mut vec![],
        };
        let result = self.role_contract(state, role).and_then(|contract| {
            let contract = contract.ok_or_else(|| {
                Error::undefined(format!("no registered instance for {role}"))
            })?;
            let events = RefCell::default();
            let callback = Callback {
                role,
                contract,
                sender,
                events,
            };
            let ctx = Ctx {
                callback: Some(&callback),
                ..ctx.clone()
            };
            self.execute(&ctx, state, &callback.contract, sender, msg, &[])?;
            Ok(callback.events.take())
        });
        let batch = branch.into_batch();
        let used = gas.used().min(gas_limit);
        let result = match result {
            Err(Error::OutOfGas) => Err(Error::undefined(format!(
                "{role} callback exceeded gas limit {gas_limit}"
            ))),
            Err(error) => Err(error),
            Ok(events) => {
                apply(batch, store).map(|()| events).map_err(Into::into)
            }
        };
        (used, result)
    }
}

/// Flushes a file, or the entries of a directory, to disk.
fn sync(path: &Path) -> Result<()> {
    File::open(path)
        .and_then(|file| file.sync_all())
        .map_err(|e: io::Error| {
            Error::Store(format!("sync {}: {e}", path.display()))
        })
}

fn message_info(sender: &[u8], funds: &[Coin]) -> Vec<u8> {
    wire::to_json(&wire::MessageInfo {
        sender: address::encode(sender),
        funds: funds
            .iter()
            .map(|coin| wire::Coin {
                denom: coin.denom.clone(),
                amount: coin.amount.to_string(),
            })
            .collect(),
    })
}

/// Unpacks one gzip member of at most the size limit.
fn gunzip(archive: &[u8]) -> Result<Vec<u8>, String> {
    let limit = || format!("max {MAX_WASM_SIZE} bytes: exceeds limit");
    if archive.len() > MAX_WASM_SIZE {
        return Err(limit());
    }
    let mut wasm = vec![];
    flate2::read::GzDecoder::new(archive)
        .take(MAX_WASM_SIZE as u64 + 1)
        .read_to_end(&mut wasm)
        .map_err(|e| e.to_string())?;
    if wasm.len() > MAX_WASM_SIZE {
        return Err(limit());
    }
    Ok(wasm)
}
