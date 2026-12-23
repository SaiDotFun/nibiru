//! `Sdb`: the journal revm runs on. It mirrors `evm/evmstate/sdb_statedb.go`.
//!
//! Every balance, nonce, code and storage access goes to one store branch,
//! and precompiles write to the same branch. A checkpoint therefore covers
//! Cosmos-side writes too, and no second copy of a balance can go stale.
//! Only bookkeeping that exists purely for EVM rules is kept here: warm
//! addresses and slots, logs, events, and created or destroyed accounts.

use crate::layout::{self, corrupt, EVM};
use nibiru_node_fees::{Account as AuthAccount, Accounts, Bank, NativeBank};
use nibiru_node_store::{store_key, Checkpoint, Overlay};
use nibiru_node_types::{Error, Event, KvRead, KvWrite, Result};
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

/// Reverses one bookkeeping change.
enum Undo {
    Warm(Address),
    WarmSlot(Address, U256),
    Transient(Address, U256, U256),
    Status(Address, Option<Status>),
}

struct Mark {
    store: Checkpoint,
    undo: usize,
    logs: usize,
    log_bytes: usize,
    events: usize,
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
    /// State before this transaction.
    base: &'a dyn KvRead,
    db: BlockHashes<'a>,
    no_state: (),
    logs: Vec<Log>,
    log_bytes: usize,
    warm: AddressMap<HashSet<U256>>,
    precompiles: AddressSet,
    transient: HashMap<(Address, U256), U256>,
    status: BTreeMap<Address, Status>,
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
            db,
            no_state: (),
            logs: Vec::new(),
            log_bytes: 0,
            warm: AddressMap::default(),
            precompiles: AddressSet::default(),
            transient: HashMap::new(),
            status: BTreeMap::new(),
            undo: Vec::new(),
            marks: Vec::new(),
            code: HashMap::new(),
            scratch: Account::default(),
            alias_registry: None,
            fault: None,
        }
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
        Ok(self.account(addr)?.is_some()
            || self.status.get(&addr) == Some(&Status::Destroyed))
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
        if self.account(addr)?.is_none() {
            Accounts::create(&mut self.store, &addr[..])?;
        }
        self.set_status(addr, Status::Created);
        Ok(())
    }

    /// An overflow is an error of the node here and a failed transaction in Go.
    /// It cannot happen: every amount comes out of a balance, and the supply of
    /// NIBI is far below 2^256 wei.
    pub fn add_balance(&mut self, addr: Address, wei: U256) -> Result<()> {
        if wei.is_zero() {
            return Ok(());
        }
        let account = self.bank_address(addr)?;
        self.events
            .extend(self.bank.add_wei(&mut self.store, &account, wei)?);
        Ok(())
    }

    pub fn sub_balance(&mut self, addr: Address, wei: U256) -> Result<()> {
        if wei.is_zero() {
            return Ok(());
        }
        let account = self.bank_address(addr)?;
        self.events
            .extend(self.bank.sub_wei(&mut self.store, &account, wei)?);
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
        Ok((
            layout::load_slot(self.base, &addr, slot)?,
            layout::load_slot(&self.store, &addr, slot)?,
        ))
    }

    pub(crate) fn slot_is_cold(&self, addr: Address, slot: U256) -> bool {
        !self.warm.get(&addr).is_some_and(|s| s.contains(&slot))
    }

    fn set_status(&mut self, addr: Address, status: Status) {
        let old = self.status.insert(addr, status);
        self.undo.push(Undo::Status(addr, old));
    }

    /// Removes destroyed accounts. Value that reached one after its
    /// destruction goes to the evm module, which keeps supply constant.
    /// Storage slots stay behind, as in Go.
    pub fn remove_destroyed(&mut self) -> Result<()> {
        let gone: Vec<Address> = self
            .status
            .iter()
            .filter(|(_, s)| **s == Status::Destroyed)
            .map(|(a, _)| *a)
            .collect();
        for addr in gone {
            let left = self.balance(addr)?;
            self.move_balance(addr, EVM_MODULE, left)?;
            Accounts::remove(&mut self.store, &addr[..])?;
        }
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
        let original_value =
            layout::load_slot(self.base, &addr, key).map_err(fail)?;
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
        let mut run = || -> Result<SelfDestructResult> {
            let target_exists = !self.is_empty(target)?;
            let previously_destroyed =
                self.status.get(&addr) == Some(&Status::Destroyed);
            let value = self.balance(addr)?;
            // Credit first, then clear: naming itself as target burns the value.
            self.add_balance(target, value)?;
            self.set_status(addr, Status::Destroyed);
            let left = self.balance(addr)?;
            self.sub_balance(addr, left)?;
            Ok(SelfDestructResult {
                had_value: !value.is_zero(),
                target_exists,
                previously_destroyed,
            })
        };
        run().map(|r| StateLoad::new(r, cold)).map_err(fail)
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
            let mut acc = match self.account(addr)? {
                Some(a) => a,
                None => Accounts::create(&mut self.store, &addr[..])?,
            };
            layout::set_code_hash(&mut acc, hash);
            Accounts::set(&mut self.store, &addr[..], &acc)?;
            if raw.is_empty() {
                return Ok(());
            }
            self.store.set(&layout::code_key(&hash), &raw)
        };
        let result = run();
        self.note(result);
    }

    fn checkpoint(&mut self) -> JournalCheckpoint {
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
