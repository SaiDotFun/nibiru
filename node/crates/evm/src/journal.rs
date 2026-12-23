//! `Sdb`: the journal revm runs on. It mirrors `evm/evmstate/sdb_statedb.go`.
//!
//! Every balance, nonce, code and storage access goes to one store branch,
//! and precompiles write to the same branch. A checkpoint therefore covers
//! Cosmos-side writes too, and no second copy of a balance can go stale.
//! Only bookkeeping that exists purely for EVM rules is kept here: warm
//! addresses and slots, logs, events, and created or destroyed accounts.

use crate::layout::{self, corrupt, EVM};
use nibiru_node_fees::{
    Account as AuthAccount, Accounts, Bank, GasKv, NativeBank,
};
use nibiru_node_store::{store_key, Checkpoint, Overlay};
use nibiru_node_types::{
    Batch, Error, Event, GasMeter, KvRead, KvWrite, MemStore, Result,
};
use revm::context_interface::context::{
    SStoreResult, SelfDestructResult, StateLoad,
};
use revm::context_interface::journaled_state::account::JournaledAccount;
use revm::context_interface::journaled_state::{
    AccountInfoLoad, AccountLoad, JournalCheckpoint, JournalLoadError,
    JournalTr, TransferError,
};
use revm::database_interface::{DBErrorMarker, Database};
use revm::primitives::{
    address, hardfork::SpecId, Address, AddressMap, AddressSet, Bytes, HashSet,
    Log, B256, KECCAK_EMPTY, U256,
};
use revm::state::{Account, AccountInfo, Bytecode};
use std::borrow::Cow;
use std::cmp::Reverse;
use std::collections::{BTreeMap, HashMap};

/// Module address of `evm`.
pub const EVM_MODULE: Address =
    address!("603871c2ddd41c26ee77495e2e31e6de7f9957e0");
/// Caller of read-only ERC-20 queries made by the chain itself.
pub const EVM_READONLY: Address =
    address!("f9326317c0cc8bde88c2342da4ee8999bb918080");

const MAX_LOGS: usize = 65_536;
const MAX_LOG_BYTES: usize = 4 * 1024 * 1024;

/// `nibiru_node_types::Error` in the shape revm asks for.
#[derive(Debug, thiserror::Error)]
#[error(transparent)]
pub struct StateError(pub Error);
impl DBErrorMarker for StateError {}
impl From<Error> for StateError {
    fn from(e: Error) -> Self {
        Self(e)
    }
}
type LoadResult<T> =
    std::result::Result<StateLoad<T>, JournalLoadError<StateError>>;
type DbResult<T> = std::result::Result<T, StateError>;

/// revm's `Database`. The journal answers every state read, so the only
/// question left for the database is the hash of an earlier block.
pub struct BlockHashes<'a>(pub &'a dyn Fn(u64) -> B256);

impl Database for BlockHashes<'_> {
    type Error = StateError;
    fn basic(&mut self, _: Address) -> DbResult<Option<AccountInfo>> {
        Err(unsupported("basic"))
    }
    fn code_by_hash(&mut self, _: B256) -> DbResult<Bytecode> {
        Err(unsupported("code_by_hash"))
    }
    fn storage(&mut self, _: Address, _: U256) -> DbResult<U256> {
        Err(unsupported("storage"))
    }
    fn block_hash(&mut self, number: u64) -> DbResult<B256> {
        Ok((self.0)(number))
    }
}

fn unsupported(what: &str) -> StateError {
    StateError(Error::Unsupported(format!("{what} in this journal")))
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Status {
    Created,
    Destroyed,
}

/// The newest mark of an account.
#[derive(Clone, Copy)]
struct Marked {
    status: Status,
    level: u64,
    /// Counts the first marks of accounts. A later mark at the same level
    /// keeps the number.
    order: u64,
}

/// Reverses one bookkeeping change.
enum Undo {
    Warm(Address),
    WarmSlot(Address, U256),
    Transient(Address, U256, U256),
    Status(Address, Option<Marked>),
}

struct Mark {
    store: Checkpoint,
    undo: usize,
    logs: usize,
    log_bytes: usize,
    events: usize,
}

/// A read of Go's `SDB`, by the name of its method.
#[derive(Clone, Copy, Debug)]
pub(crate) enum Read {
    Account(Address),
    Nonce(Address),
    Balance(Address),
    Code(Address),
    CodeSize(Address),
    State(Address, U256),
    CommittedState(Address, U256),
}

/// Runs `f` on the store. With a meter, each operation costs gas.
fn paid<T>(
    store: &mut Overlay<&dyn KvRead>,
    meter: &mut Option<&mut dyn GasMeter>,
    f: impl FnOnce(&mut dyn KvWrite) -> T,
) -> T {
    match meter {
        Some(meter) => f(&mut GasKv::new(store, &mut **meter)),
        None => f(store),
    }
}

pub struct Sdb<'a> {
    pub store: Overlay<&'a dyn KvRead>,
    pub bank: &'a dyn Bank,
    /// Events of Cosmos modules, in emission order.
    pub events: Vec<Event>,
    /// Applies the per-transaction log limits of upgrade-gated chains.
    pub limit_logs: bool,
    /// Set once a log limit is hit; the transaction then fails as a whole.
    pub log_limit: Option<String>,
    /// The meter of a Cosmos message, which pays for the store work of its
    /// EVM calls. An Ethereum transaction has none: that work is free there.
    /// Methods of `Sdb` that write charge it. Reads are free, because Go makes
    /// others: `charge` lists those.
    pub(crate) meter: Option<&'a mut (dyn GasMeter + 'a)>,
    /// State before this transaction.
    base: &'a dyn KvRead,
    /// Writes that `commit` has added to that state.
    committed: Batch,
    db: BlockHashes<'a>,
    no_state: (),
    logs: Vec<Log>,
    log_bytes: usize,
    warm: AddressMap<HashSet<U256>>,
    precompiles: AddressSet,
    transient: HashMap<(Address, U256), U256>,
    status: BTreeMap<Address, Marked>,
    /// The last `Marked::order`.
    marked: u64,
    /// Goes up where Go takes a snapshot: at each checkpoint and after each
    /// revert.
    pub(crate) level: u64,
    undo: Vec<Undo>,
    marks: Vec<Mark>,
    code: HashMap<B256, Bytecode>,
    scratch: Account,
    pub(crate) alias_registry: Option<Vec<u8>>,
    /// First failure in a method whose signature has no room for one.
    fault: Option<Error>,
}

impl<'a> Sdb<'a> {
    pub fn open(
        base: &'a dyn KvRead,
        bank: &'a dyn Bank,
        block_hash: &'a dyn Fn(u64) -> B256,
    ) -> Result<Self> {
        // Item 9 of the evm store maps plugin names to contract addresses.
        let registry = base.get(&store_key(EVM, b"\x09wasm-20-registry\0"))?;
        if registry.as_ref().is_some_and(|r| r.len() != 32) {
            return Err(corrupt("alias registry address"));
        }
        Ok(Self {
            alias_registry: registry,
            ..Self::bare(base, bank, BlockHashes(block_hash))
        })
    }

    fn bare(
        base: &'a dyn KvRead,
        bank: &'a dyn Bank,
        db: BlockHashes<'a>,
    ) -> Self {
        Self {
            store: Overlay::new(base),
            base,
            bank,
            events: Vec::new(),
            limit_logs: false,
            log_limit: None,
            meter: None,
            committed: Batch::new(),
            db,
            no_state: (),
            logs: Vec::new(),
            log_bytes: 0,
            warm: AddressMap::default(),
            precompiles: AddressSet::default(),
            transient: HashMap::new(),
            status: BTreeMap::new(),
            marked: 0,
            level: 0,
            undo: Vec::new(),
            marks: Vec::new(),
            code: HashMap::new(),
            scratch: Account::default(),
            alias_registry: None,
            fault: None,
        }
    }

    /// Runs `f` on the state, at the cost of the message that has the meter.
    pub(crate) fn paid<T>(
        &mut self,
        f: impl FnOnce(&mut dyn KvWrite) -> T,
    ) -> T {
        paid(&mut self.store, &mut self.meter, f)
    }

    /// Charges for reads that Go makes at this point. Free without a meter.
    pub(crate) fn charge(&mut self, reads: &[Read]) -> Result<()> {
        if self.meter.is_none() {
            return Ok(());
        }
        reads.iter().try_for_each(|read| self.charge_one(*read))
    }

    fn charge_one(&mut self, read: Read) -> Result<()> {
        match read {
            Read::Nonce(addr) => {
                self.paid(|kv| Accounts::get(kv, &addr[..]))?;
            }
            Read::Account(addr) => {
                if self.paid(|kv| Accounts::get(kv, &addr[..]))?.is_some() {
                    self.charge_one(Read::Balance(addr))?;
                }
            }
            Read::Balance(addr) => {
                let account = self.paid_bank_address(addr)?;
                let bank = self.bank;
                self.paid(|kv| bank.wei_balance(kv, &account))?;
            }
            Read::Code(addr) => {
                let hash = self
                    .account(addr)?
                    .map_or(B256::ZERO, |a| layout::code_hash(&a));
                self.charge_one(Read::Account(addr))?;
                if hash != KECCAK_EMPTY {
                    self.paid(|kv| kv.get(&layout::code_key(&hash)))?;
                }
            }
            Read::CodeSize(addr) => {
                let has_code = self
                    .account(addr)?
                    .is_some_and(|a| layout::code_hash(&a) != KECCAK_EMPTY);
                self.charge_one(Read::Account(addr))?;
                if has_code {
                    self.charge_one(Read::Code(addr))?;
                }
            }
            Read::State(addr, slot) => {
                self.paid(|kv| kv.get(&layout::slot_key(&addr, slot)))?;
            }
            Read::CommittedState(addr, slot) => {
                let key = layout::slot_key(&addr, slot);
                let value = self.committed_record(&key)?;
                self.charge_as_if(&key, value, |kv, key| kv.get(key).map(drop))?;
            }
        }
        Ok(())
    }

    /// Charges what `f` would cost if the record at `key` held `value`.
    pub(crate) fn charge_as_if(
        &mut self,
        key: &[u8],
        value: Option<Vec<u8>>,
        f: impl FnOnce(&mut GasKv<'_>, &[u8]) -> Result<()>,
    ) -> Result<()> {
        let Some(meter) = &mut self.meter else {
            return Ok(());
        };
        let mut record = MemStore::default();
        if let Some(value) = value {
            record.set(key, &value)?;
        }
        f(&mut GasKv::new(&mut record, &mut **meter), key)
    }

    fn committed_record(&self, key: &[u8]) -> Result<Option<Vec<u8>>> {
        match self.committed.get(key) {
            Some(value) => Ok(value.clone()),
            None => self.base.get(key),
        }
    }

    fn paid_bank_address(&mut self, addr: Address) -> Result<Vec<u8>> {
        let registry = self.alias_registry.as_deref();
        paid(&mut self.store, &mut self.meter, |kv| {
            layout::bank_address(kv, registry, addr)
        })
    }

    pub fn take_fault(&mut self) -> Result<()> {
        self.fault.take().map_or(Ok(()), Err)
    }

    pub fn bank_address(&self, addr: Address) -> Result<Vec<u8>> {
        layout::bank_address(&self.store, self.alias_registry.as_deref(), addr)
    }

    pub fn account(&self, addr: Address) -> Result<Option<AuthAccount>> {
        Ok(Accounts::get(&self.store, &addr[..])?)
    }

    pub fn balance(&self, addr: Address) -> Result<U256> {
        Ok(self
            .bank
            .wei_balance(&self.store, &self.bank_address(addr)?)?)
    }

    pub fn nonce(&self, addr: Address) -> Result<u64> {
        Ok(self.account(addr)?.map_or(0, |a| a.base().sequence))
    }

    /// Does nothing for an address without an account, as in Go.
    pub fn set_nonce(&mut self, addr: Address, nonce: u64) -> Result<()> {
        if let Some(mut acc) = self.account(addr)? {
            acc.base_mut().sequence = nonce;
            Accounts::set(&mut self.store, &addr[..], &acc)?;
        }
        Ok(())
    }

    pub fn exists(&self, addr: Address) -> Result<bool> {
        Ok(self.account(addr)?.is_some() || self.is_destroyed(addr))
    }

    /// EIP-161 emptiness. A bank balance without an auth account is empty.
    pub fn is_empty(&self, addr: Address) -> Result<bool> {
        Ok(match self.account(addr)? {
            None => true,
            Some(a) => {
                a.base().sequence == 0
                    && layout::code_hash(&a) == KECCAK_EMPTY
                    && self.balance(addr)?.is_zero()
            }
        })
    }

    pub fn code_size(&mut self, addr: Address) -> Result<usize> {
        let hash = self
            .account(addr)?
            .map_or(KECCAK_EMPTY, |a| layout::code_hash(&a));
        Ok(self.code(hash)?.original_bytes().len())
    }

    pub fn code(&mut self, hash: B256) -> Result<Bytecode> {
        if hash == KECCAK_EMPTY || hash.is_zero() {
            return Ok(Bytecode::default());
        }
        if let Some(code) = self.code.get(&hash) {
            return Ok(code.clone());
        }
        let raw = self
            .store
            .get(&layout::code_key(&hash))?
            .unwrap_or_default();
        let code = Bytecode::new_legacy(raw.into());
        self.code.insert(hash, code.clone());
        Ok(code)
    }

    pub fn create_account(&mut self, addr: Address) -> Result<()> {
        self.charge(&[Read::Balance(addr), Read::Account(addr)])?;
        let metered = self.meter.is_some();
        self.paid(|kv| match Accounts::get(kv, &addr[..])? {
            None => Accounts::create(kv, &addr[..]).map(drop),
            // Go writes it back unchanged, which only a meter sees.
            Some(account) if metered => Accounts::set(kv, &addr[..], &account),
            Some(_) => Ok(()),
        })?;
        self.charge_unchanged_balance(addr)?;
        self.set_status(addr, Status::Created);
        Ok(())
    }

    /// Every `SetAccount` in Go ends with a look at the balance.
    fn charge_unchanged_balance(&mut self, addr: Address) -> Result<()> {
        if self.meter.is_some() {
            self.paid_bank_address(addr)?;
        }
        self.charge(&[Read::Balance(addr)])
    }

    /// An overflow is an error of the node here and a failed transaction in Go.
    /// It cannot happen: every amount comes out of a balance, and the supply of
    /// NIBI is far below 2^256 wei.
    pub fn add_balance(&mut self, addr: Address, wei: U256) -> Result<()> {
        self.charge(&[Read::Balance(addr)])?;
        if wei.is_zero() {
            return Ok(());
        }
        let account = self.paid_bank_address(addr)?;
        let bank = self.bank;
        let events = self.paid(|kv| bank.add_wei(kv, &account, wei))?;
        self.events.extend(events);
        Ok(())
    }

    pub fn sub_balance(&mut self, addr: Address, wei: U256) -> Result<()> {
        self.charge(&[Read::Balance(addr)])?;
        if wei.is_zero() {
            return Ok(());
        }
        let account = self.paid_bank_address(addr)?;
        let bank = self.bank;
        let events = self.paid(|kv| bank.sub_wei(kv, &account, wei))?;
        self.events.extend(events);
        Ok(())
    }

    pub fn move_balance(
        &mut self,
        from: Address,
        to: Address,
        wei: U256,
    ) -> Result<()> {
        self.sub_balance(from, wei)?;
        self.add_balance(to, wei)
    }

    /// Marks `addr` warm and reports whether it was cold.
    pub fn warm_address(&mut self, addr: Address) -> bool {
        let cold = !self.warm.contains_key(&addr);
        if cold {
            self.warm.insert(addr, HashSet::default());
            self.undo.push(Undo::Warm(addr));
        }
        cold
    }

    pub fn is_warm(&self, addr: Address) -> bool {
        self.warm.contains_key(&addr)
    }

    pub fn warm_slot(&mut self, addr: Address, slot: U256) -> bool {
        self.warm_address(addr);
        let cold = self.warm.entry(addr).or_default().insert(slot);
        if cold {
            self.undo.push(Undo::WarmSlot(addr, slot));
        }
        cold
    }

    /// The value before this transaction and the value now.
    pub(crate) fn slot(
        &self,
        addr: Address,
        slot: U256,
    ) -> Result<(U256, U256)> {
        let key = layout::slot_key(&addr, slot);
        Ok((
            layout::slot_value(self.committed_record(&key)?),
            layout::load_slot(&self.store, &addr, slot)?,
        ))
    }

    pub(crate) fn slot_is_cold(&self, addr: Address, slot: U256) -> bool {
        !self.warm.get(&addr).is_some_and(|s| s.contains(&slot))
    }

    fn set_status(&mut self, addr: Address, status: Status) {
        let level = self.level;
        let old = self.status.get(&addr).copied();
        let order = match old {
            Some(old) if old.level == level => old.order,
            _ => {
                self.marked += 1;
                self.marked
            }
        };
        let new = Marked {
            status,
            level,
            order,
        };
        self.status.insert(addr, new);
        self.undo.push(Undo::Status(addr, old));
    }

    pub(crate) fn mark_destroyed(&mut self, addr: Address) {
        self.set_status(addr, Status::Destroyed);
    }

    fn is_destroyed(&self, addr: Address) -> bool {
        self.status
            .get(&addr)
            .is_some_and(|m| m.status == Status::Destroyed)
    }

    /// In the order of removal: from the newest level to the oldest, and by
    /// first mark within a level.
    fn destroyed(&self) -> Vec<Address> {
        let mut gone: Vec<_> = self
            .status
            .iter()
            .filter(|(_, m)| m.status == Status::Destroyed)
            .map(|(addr, m)| (Reverse(m.level), m.order, *addr))
            .collect();
        gone.sort_unstable();
        gone.into_iter().map(|(.., addr)| addr).collect()
    }

    /// Removes destroyed accounts. Value that reached one after its
    /// destruction goes to the evm module, which keeps supply constant.
    /// Storage slots stay behind, as in Go.
    pub fn remove_destroyed(&mut self) -> Result<()> {
        for addr in self.destroyed() {
            let left = self.balance(addr)?;
            self.charge(&[Read::Balance(addr)])?;
            self.move_balance(addr, EVM_MODULE, left)?;
            self.paid(|kv| Accounts::remove(kv, &addr[..]))?;
        }
        Ok(())
    }

    /// `SDB.Commit` between two calls of one message. From here on SSTORE takes
    /// the values written so far as the original ones.
    pub(crate) fn commit(&mut self) -> Result<()> {
        self.remove_destroyed()?;
        self.committed.clone_from(self.store.writes());
        Ok(())
    }

    fn info(
        &mut self,
        addr: Address,
        with_code: bool,
    ) -> Result<(AccountInfo, bool)> {
        let acc = self.account(addr)?;
        let balance = self.balance(addr)?;
        let (nonce, code_hash) = match &acc {
            Some(a) => (a.base().sequence, layout::code_hash(a)),
            // Zero, not the hash of empty code: EXTCODEHASH pushes it when the
            // address holds coins but has no account.
            None => (0, B256::ZERO),
        };
        let empty = acc.is_none()
            || (nonce == 0 && code_hash == KECCAK_EMPTY && balance.is_zero());
        let code = if with_code {
            Some(self.code(code_hash)?)
        } else {
            None
        };
        Ok((
            AccountInfo {
                balance,
                nonce,
                code_hash,
                account_id: None,
                code,
            },
            empty,
        ))
    }

    fn note<T: Default>(&mut self, result: Result<T>) -> T {
        result.unwrap_or_else(|e| {
            self.fault.get_or_insert(e);
            T::default()
        })
    }
}

fn fail(e: Error) -> JournalLoadError<StateError> {
    JournalLoadError::DBError(e.into())
}

impl<'a> JournalTr for Sdb<'a> {
    type Database = BlockHashes<'a>;
    type State = ();
    type JournaledAccount<'b>
        = JournaledAccount<'b, BlockHashes<'a>>
    where
        Self: 'b;

    fn new(db: BlockHashes<'a>) -> Self {
        static EMPTY: nibiru_node_types::MemStore =
            nibiru_node_types::MemStore(BTreeMap::new());
        Self::bare(&EMPTY, &NativeBank, db)
    }

    fn db_and_state(&self) -> (&BlockHashes<'a>, &()) {
        (&self.db, &self.no_state)
    }
    fn db_and_state_mut(&mut self) -> (&mut BlockHashes<'a>, &mut ()) {
        (&mut self.db, &mut self.no_state)
    }

    fn sload_skip_cold_load(
        &mut self,
        addr: Address,
        key: U256,
        skip: bool,
    ) -> LoadResult<U256> {
        if skip && self.slot_is_cold(addr, key) {
            return Err(JournalLoadError::ColdLoadSkipped);
        }
        let cold = self.warm_slot(addr, key);
        let value = layout::load_slot(&self.store, &addr, key).map_err(fail)?;
        Ok(StateLoad::new(value, cold))
    }

    fn sstore_skip_cold_load(
        &mut self,
        addr: Address,
        key: U256,
        new_value: U256,
        skip: bool,
    ) -> LoadResult<SStoreResult> {
        if skip && self.slot_is_cold(addr, key) {
            return Err(JournalLoadError::ColdLoadSkipped);
        }
        let cold = self.warm_slot(addr, key);
        // The value before this transaction. It ignores account creation, so
        // slots left by a destroyed contract still count.
        let original_value = self
            .committed_record(&layout::slot_key(&addr, key))
            .map(layout::slot_value)
            .map_err(fail)?;
        let present_value =
            layout::load_slot(&self.store, &addr, key).map_err(fail)?;
        layout::store_slot(&mut self.store, &addr, key, new_value)
            .map_err(fail)?;
        Ok(StateLoad::new(
            SStoreResult {
                original_value,
                present_value,
                new_value,
            },
            cold,
        ))
    }

    fn tload(&mut self, addr: Address, key: U256) -> U256 {
        self.transient
            .get(&(addr, key))
            .copied()
            .unwrap_or_default()
    }
    fn tstore(&mut self, addr: Address, key: U256, value: U256) {
        let old = self
            .transient
            .insert((addr, key), value)
            .unwrap_or_default();
        self.undo.push(Undo::Transient(addr, key, old));
    }

    fn log(&mut self, log: Log) {
        let size = log.data.data.len();
        if self.limit_logs {
            if self.log_limit.is_some() {
                return;
            }
            if self.logs.len() >= MAX_LOGS {
                self.log_limit = Some(format!(
                    "StateDB error: maximum number of logs per transaction ({MAX_LOGS}) exceeded"
                ));
                return;
            }
            if size > MAX_LOG_BYTES - self.log_bytes {
                self.log_limit = Some(format!(
                    "StateDB error: maximum log data per transaction ({MAX_LOG_BYTES} bytes) exceeded"
                ));
                return;
            }
        }
        self.log_bytes += size;
        self.logs.push(log);
    }
    fn take_logs(&mut self) -> Vec<Log> {
        std::mem::take(&mut self.logs)
    }
    fn logs(&self) -> &[Log] {
        &self.logs
    }

    fn selfdestruct(
        &mut self,
        addr: Address,
        target: Address,
        skip: bool,
    ) -> LoadResult<SelfDestructResult> {
        if skip && !self.is_warm(target) {
            return Err(JournalLoadError::ColdLoadSkipped);
        }
        let cold = self.warm_address(target);
        // `Tolls` has charged for this, if the opcode can pay for itself.
        let meter = self.meter.take();
        let mut run = || -> Result<SelfDestructResult> {
            let target_exists = !self.is_empty(target)?;
            let previously_destroyed = self.is_destroyed(addr);
            let value = self.balance(addr)?;
            // Credit first, then clear: naming itself as target burns the value.
            self.add_balance(target, value)?;
            self.mark_destroyed(addr);
            let left = self.balance(addr)?;
            self.sub_balance(addr, left)?;
            Ok(SelfDestructResult {
                had_value: !value.is_zero(),
                target_exists,
                previously_destroyed,
            })
        };
        let result = run();
        self.meter = meter;
        result.map(|r| StateLoad::new(r, cold)).map_err(fail)
    }

    fn warm_access_list(&mut self, list: AddressMap<HashSet<U256>>) {
        for (addr, slots) in list {
            self.warm_address(addr);
            for slot in slots {
                self.warm_slot(addr, slot);
            }
        }
    }
    fn warm_coinbase_account(&mut self, addr: Address) {
        self.warm_address(addr);
    }
    fn warm_precompiles(&mut self, addrs: &AddressSet) {
        for addr in addrs {
            self.warm_address(*addr);
        }
        self.precompiles.clone_from(addrs);
    }
    fn precompile_addresses(&self) -> &AddressSet {
        &self.precompiles
    }

    fn set_spec_id(&mut self, _: SpecId) {}
    fn set_eip7708_config(&mut self, _: bool, _: bool) {}
    /// Empty accounts are never cleared, so touching one has no effect.
    fn touch_account(&mut self, _: Address) {}

    fn transfer(
        &mut self,
        from: Address,
        to: Address,
        wei: U256,
    ) -> DbResult<Option<TransferError>> {
        if self.balance(from)? < wei {
            return Ok(Some(TransferError::OutOfFunds));
        }
        self.move_balance(from, to, wei)?;
        Ok(None)
    }
    fn transfer_loaded(
        &mut self,
        from: Address,
        to: Address,
        wei: U256,
    ) -> Option<TransferError> {
        self.transfer(from, to, wei).unwrap_or_else(|e| {
            self.fault.get_or_insert(e.0);
            None
        })
    }
    fn caller_accounting_journal_entry(&mut self, _: Address, _: U256, _: bool) {
    }
    fn balance_incr(&mut self, addr: Address, wei: U256) -> DbResult<()> {
        Ok(self.add_balance(addr, wei)?)
    }
    fn nonce_bump_journal_entry(&mut self, _: Address) {}

    fn load_account(&mut self, addr: Address) -> DbResult<StateLoad<&Account>> {
        self.load_account_with_code(addr)
    }
    fn load_account_with_code(
        &mut self,
        addr: Address,
    ) -> DbResult<StateLoad<&Account>> {
        let cold = self.warm_address(addr);
        self.scratch = Account::from(self.info(addr, true)?.0);
        Ok(StateLoad::new(&self.scratch, cold))
    }
    fn load_account_delegated(
        &mut self,
        addr: Address,
    ) -> DbResult<StateLoad<AccountLoad>> {
        let cold = self.warm_address(addr);
        let is_empty = self.is_empty(addr)?;
        Ok(StateLoad::new(
            AccountLoad {
                is_delegate_account_cold: None,
                is_empty,
            },
            cold,
        ))
    }
    // Only revm's own transaction handler and frame setup edit accounts this
    // way, and `exec` replaces both.
    fn load_account_mut_skip_cold_load(
        &mut self,
        _: Address,
        _: bool,
    ) -> LoadResult<Self::JournaledAccount<'_>> {
        Err(JournalLoadError::DBError(unsupported(
            "a journaled account",
        )))
    }
    fn load_account_mut_optional_code(
        &mut self,
        _: Address,
        _: bool,
    ) -> DbResult<StateLoad<Self::JournaledAccount<'_>>> {
        Err(unsupported("a journaled account"))
    }

    fn set_code_with_hash(&mut self, addr: Address, code: Bytecode, hash: B256) {
        let raw: Bytes = code.original_bytes();
        let mut run = || -> Result<()> {
            self.charge(&[Read::Account(addr)])?;
            self.paid(|kv| {
                let mut acc = match Accounts::get(kv, &addr[..])? {
                    Some(a) => a,
                    None => Accounts::create(kv, &addr[..])?,
                };
                layout::set_code_hash(&mut acc, hash);
                Accounts::set(kv, &addr[..], &acc)
            })?;
            self.charge_unchanged_balance(addr)?;
            let key = layout::code_key(&hash);
            if raw.is_empty() {
                return self.charge_as_if(&key, None, |kv, key| kv.delete(key));
            }
            self.paid(|kv| kv.set(&key, &raw))
        };
        let result = run();
        self.note(result);
    }

    fn checkpoint(&mut self) -> JournalCheckpoint {
        self.level += 1;
        self.marks.push(Mark {
            store: self.store.checkpoint(),
            undo: self.undo.len(),
            logs: self.logs.len(),
            log_bytes: self.log_bytes,
            events: self.events.len(),
        });
        JournalCheckpoint {
            log_i: self.logs.len(),
            journal_i: self.marks.len() - 1,
            selfdestructed_i: 0,
        }
    }
    fn checkpoint_commit(&mut self) {
        let mark = self
            .marks
            .pop()
            .expect("a commit closes an open checkpoint");
        self.store.commit(mark.store);
    }
    fn checkpoint_revert(&mut self, checkpoint: JournalCheckpoint) {
        assert!(
            checkpoint.journal_i < self.marks.len(),
            "checkpoint is already closed"
        );
        self.level += 1;
        self.marks.truncate(checkpoint.journal_i + 1);
        let mark = self.marks.pop().expect("checked above");
        self.store.revert(mark.store);
        self.logs.truncate(mark.logs);
        self.log_bytes = mark.log_bytes;
        self.events.truncate(mark.events);
        for undo in self.undo.drain(mark.undo..).rev() {
            match undo {
                Undo::Warm(a) => {
                    self.warm.remove(&a);
                }
                Undo::WarmSlot(a, s) => {
                    if let Some(slots) = self.warm.get_mut(&a) {
                        slots.remove(&s);
                    }
                }
                Undo::Transient(a, s, old) => {
                    self.transient.insert((a, s), old);
                }
                Undo::Status(a, old) => {
                    match old {
                        Some(s) => self.status.insert(a, s),
                        None => self.status.remove(&a),
                    };
                }
            }
        }
    }
    fn create_account_checkpoint(
        &mut self,
        caller: Address,
        addr: Address,
        wei: U256,
        _: SpecId,
    ) -> std::result::Result<JournalCheckpoint, TransferError> {
        let acc = self.account(addr);
        if let Some(acc) = self.note(acc) {
            let hash = layout::code_hash(&acc);
            if acc.base().sequence != 0
                || (hash != KECCAK_EMPTY && !hash.is_zero())
            {
                return Err(TransferError::CreateCollision);
            }
        }
        let checkpoint = self.checkpoint();
        let mut run = || -> Result<()> {
            // Go looks for the account, creates it if it is missing, and
            // creates it as a contract in any case.
            if self.meter.is_some() {
                self.charge(&[Read::Account(addr)])?;
                if !self.exists(addr)? {
                    self.create_account(addr)?;
                }
            }
            self.create_account(addr)?;
            self.set_nonce(addr, 1)?;
            self.move_balance(caller, addr, wei)
        };
        let result = run();
        self.note(result);
        Ok(checkpoint)
    }
    fn depth(&self) -> usize {
        self.marks.len()
    }

    fn commit_tx(&mut self) {}
    fn discard_tx(&mut self) {}
    fn finalize(&mut self) {}

    fn load_account_info_skip_cold_load(
        &mut self,
        addr: Address,
        with_code: bool,
        skip: bool,
    ) -> std::result::Result<AccountInfoLoad<'_>, JournalLoadError<StateError>>
    {
        if skip && !self.is_warm(addr) {
            return Err(JournalLoadError::ColdLoadSkipped);
        }
        let is_cold = self.warm_address(addr);
        let (info, is_empty) = self.info(addr, with_code).map_err(fail)?;
        Ok(AccountInfoLoad {
            account: Cow::Owned(info),
            is_cold,
            is_empty,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn removal_order() {
        let store = MemStore::default();
        let hash = |_| B256::ZERO;
        let mut sdb = Sdb::bare(&store, &NativeBank, BlockHashes(&hash));
        let [a, b, c, d] = [4, 3, 2, 1].map(Address::with_last_byte);
        sdb.checkpoint();
        sdb.set_status(a, Status::Created);
        sdb.set_status(b, Status::Destroyed);
        sdb.set_status(a, Status::Destroyed);
        assert_eq!(sdb.destroyed(), [a, b]);

        // A newer level comes first, and an account counts at its newest one.
        let newer = sdb.checkpoint();
        sdb.set_status(c, Status::Destroyed);
        sdb.set_status(b, Status::Destroyed);
        assert_eq!(sdb.destroyed(), [c, b, a]);
        sdb.set_status(c, Status::Created);
        assert_eq!(sdb.destroyed(), [b, a]);

        // A revert brings the older marks back and starts a new level.
        sdb.checkpoint_revert(newer);
        assert_eq!(sdb.destroyed(), [a, b]);
        sdb.set_status(d, Status::Destroyed);
        assert_eq!(sdb.destroyed(), [d, a, b]);
    }
    /// The two calls of one FunToken message, with Go's commit between them.
    #[test]
    fn a_later_call_takes_the_committed_slot_as_original() {
        let store = MemStore::default();
        let hash = |_| B256::ZERO;
        let mut sdb = Sdb::bare(&store, &NativeBank, BlockHashes(&hash));
        let (token, slot) = (Address::with_last_byte(1), U256::from(5));
        let [zero, first, second] = [0, 7, 8].map(U256::from);
        let write = |sdb: &mut Sdb<'_>, value| {
            let done = sdb.sstore(token, slot, value).unwrap().data;
            (done.original_value, done.present_value)
        };
        assert_eq!(write(&mut sdb, first), (zero, zero));
        assert_eq!(sdb.slot(token, slot).unwrap(), (zero, first));
        sdb.commit().unwrap();
        assert_eq!(sdb.slot(token, slot).unwrap(), (first, first));
        assert_eq!(write(&mut sdb, second), (first, first));
        assert_eq!(sdb.slot(token, slot).unwrap(), (first, second));
    }
}
