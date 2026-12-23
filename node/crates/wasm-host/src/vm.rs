//! Runs one contract entry point in `cosmwasm-vm` against the state of the
//! current call.

use std::collections::{BTreeMap, VecDeque};
use std::ops::Bound::{Excluded, Included};
use std::panic::{catch_unwind, AssertUnwindSafe};

use cosmwasm_vm::{
    call_execute_raw, call_instantiate_raw, call_migrate_raw, call_query_raw,
    call_reply_raw, call_sudo_raw, Backend, BackendError, BackendResult, Cache,
    Checksum, GasInfo, InstanceOptions, Querier, Storage, VmError,
};
use nibiru_node_fees::GasKv;
use nibiru_node_store::Overlay;
use nibiru_node_types::{GasMeter, KvRead, KvWrite};
use nibiru_std::cw::{Binary, ContractResult, Order, Record, SystemResult};

use crate::address::{self, NibiApi};
use crate::error::{Code, Error, Result};
use crate::gas;
use crate::gojson::{self, Decode};
use crate::host::{Branch, Ctx, State, WasmHost};
use crate::keys;
use crate::wire::{self, Outcome};

pub(crate) type VmCache = Cache<NibiApi, HostStorage, HostQuerier>;

const MAX_ITERATORS: usize = 32_768;
/// Rows an iterator reads ahead. It grows to the maximum as rows are used.
const MAX_READ_AHEAD: usize = 256;
/// Bytes that all iterators of a call may hold before they stop reading ahead.
const MAX_READ_AHEAD_BYTES: usize = 8 << 20;

pub(crate) enum Entry<'a> {
    Instantiate {
        info: &'a [u8],
    },
    Execute {
        info: &'a [u8],
    },
    Migrate,
    Sudo,
    Reply,
    /// `local` queries may not call back into the chain.
    Query {
        local: bool,
    },
}

impl Entry<'_> {
    /// Type of the event that records a call without its own handling.
    pub fn event(&self) -> &'static str {
        match self {
            Self::Instantiate { .. } => "instantiate",
            Self::Execute { .. } => "execute",
            Self::Migrate => "migrate",
            Self::Sudo => "sudo",
            Self::Reply => "reply",
            Self::Query { .. } => "query",
        }
    }
}

/// The state one running contract may reach.
struct Frame<'a> {
    host: &'a WasmHost,
    ctx: Ctx<'a>,
    contract: Vec<u8>,
    prefix: Vec<u8>,
    store: &'a mut dyn Branch,
    gas: &'a mut dyn GasMeter,
    iterators: Vec<Scan>,
    undo: Undo,
    /// Bytes of the rows that iterators hold.
    held: usize,
    local: bool,
    /// A failure that must stop the caller whatever the VM reports.
    fatal: Option<Error>,
}

/// The VM needs `'static` storage and querier values, but both borrow the
/// caller's state. They hold this pointer to the frame on the caller's stack.
///
/// Safety: `call` creates the frame, passes the pointer only to an instance it
/// drops before returning, and does not touch the frame while the instance
/// lives. The VM calls one import at a time on the same thread, and a nested
/// contract call borrows from the frame through the import that started it. So
/// each `with` has the only live reference.
#[derive(Clone, Copy)]
struct FramePtr(*mut ());

impl FramePtr {
    fn new(frame: &mut Frame<'_>) -> Self {
        Self((frame as *mut Frame<'_>).cast())
    }

    fn with<T>(
        self,
        f: impl FnOnce(&mut Frame<'_>) -> Result<T>,
    ) -> BackendResult<T> {
        let frame = unsafe { &mut *self.0.cast::<Frame<'_>>() };
        let before = match gas::to_vm(frame.gas.used()) {
            Ok(before) => before,
            Err(_) => {
                return (Err(BackendError::foreign_panic()), GasInfo::free())
            }
        };
        match f(frame)
            .and_then(|value| Ok((value, gas::to_vm(frame.gas.used())?)))
        {
            Ok((value, after)) => {
                let used = after.wrapping_sub(before);
                (Ok(value), GasInfo::with_externally_used(used))
            }
            // The Go binding reports no gas for a callback that fails.
            Err(Error::OutOfGas) => {
                (Err(BackendError::out_of_gas()), GasInfo::free())
            }
            Err(Error::Panic(_)) => {
                (Err(BackendError::foreign_panic()), GasInfo::free())
            }
            Err(error @ Error::Abci { .. }) => {
                let message = error.to_string();
                (Err(BackendError::user_err(message)), GasInfo::free())
            }
            Err(error @ Error::Store(_)) => {
                let message = error.to_string();
                frame.fatal = Some(error);
                (Err(BackendError::unknown(message)), GasInfo::free())
            }
        }
    }
}

/// Earlier values of keys written while iterators were open. Each is stamped
/// with the number of iterators at the time, so iterator `i` finds the value
/// it must still see in the first entry with a stamp above `i`.
type Undo = BTreeMap<Vec<u8>, Vec<(usize, Option<Vec<u8>>)>>;

/// An open iterator. It sees the store as it was when it was opened, although
/// the contract may write before it reads the next row.
struct Scan {
    /// Position among the call's iterators.
    index: usize,
    /// Bounds of the keys not read yet.
    start: Vec<u8>,
    end: Vec<u8>,
    reverse: bool,
    rows: VecDeque<Record>,
    read_ahead: usize,
    /// No rows remain beyond `rows`.
    drained: bool,
}

impl Scan {
    /// Reads at least one row if none is held.
    fn fill(
        &mut self,
        store: &dyn KvRead,
        undo: &Undo,
        held: &mut usize,
    ) -> Result<()> {
        if !self.rows.is_empty() || self.drained || self.start >= self.end {
            return Ok(());
        }
        let (start, end) = (self.start.as_slice(), self.end.as_slice());
        let mut stored = store
            .range(Some(start), Some(end), self.reverse)?
            .peekable();
        let earlier = undo.range::<[u8], _>((Included(start), Excluded(end)));
        let earlier: Box<dyn Iterator<Item = _>> = if self.reverse {
            Box::new(earlier.rev())
        } else {
            Box::new(earlier)
        };
        let mut earlier = earlier
            .filter_map(|(key, values)| {
                let first =
                    values.partition_point(|(stamp, _)| *stamp <= self.index);
                Some((key, &values.get(first)?.1))
            })
            .peekable();

        self.drained = true;
        loop {
            let from_undo = match (stored.peek(), earlier.peek()) {
                (None, None) => break,
                (Some(Err(_)), _) | (Some(_), None) => false,
                (None, Some(_)) => true,
                (Some(Ok((s, _))), Some((e, _))) if s == *e => {
                    stored.next(); // written since
                    true
                }
                (Some(Ok((s, _))), Some((e, _))) => (*e < s) != self.reverse,
            };
            let row = if from_undo {
                match earlier.next() {
                    Some((key, Some(value))) => (key.clone(), value.clone()),
                    _ => continue, // did not exist yet
                }
            } else {
                match stored.next() {
                    Some(row) => row?,
                    None => break,
                }
            };
            *held += row.0.len() + row.1.len();
            self.rows.push_back(row);
            if self.rows.len() >= self.read_ahead || *held > MAX_READ_AHEAD_BYTES
            {
                self.drained = false;
                break;
            }
        }
        self.read_ahead = (self.read_ahead * 4).min(MAX_READ_AHEAD);
        if let Some((last, _)) = self.rows.back() {
            if self.reverse {
                self.end = last.clone();
            } else {
                self.start = [last.as_slice(), &[0]].concat();
            }
        }
        Ok(())
    }

    fn next(
        &mut self,
        store: &dyn KvRead,
        undo: &Undo,
        held: &mut usize,
    ) -> Result<Option<Record>> {
        self.fill(store, undo, held)?;
        let row = self.rows.pop_front();
        *held -= row
            .as_ref()
            .map_or(0, |(key, value)| key.len() + value.len());
        Ok(row)
    }
}

/// Keeps a key's value for the iterators opened since it was last kept.
fn keep(
    undo: &mut Undo,
    store: &dyn KvRead,
    iterators: usize,
    key: &[u8],
) -> Result<()> {
    if iterators == 0 {
        return Ok(());
    }
    let values = undo.entry(key.to_vec()).or_default();
    if values.last().is_none_or(|(stamp, _)| *stamp < iterators) {
        values.push((iterators, store.get(key)?));
    }
    Ok(())
}

impl Frame<'_> {
    fn key(&self, key: &[u8]) -> Vec<u8> {
        [&self.prefix, key].concat()
    }

    fn write(&mut self, key: &[u8], value: Option<&[u8]>) -> Result<()> {
        let key = self.key(key);
        keep(&mut self.undo, &*self.store, self.iterators.len(), &key)?;
        let mut kv = GasKv::new(self.store, self.gas);
        match value {
            Some(value) => kv.set(&key, value)?,
            None => kv.delete(&key)?,
        }
        Ok(())
    }

    fn scan(
        &mut self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<u32> {
        let mut scan = Scan {
            index: self.iterators.len(),
            start: self.key(start.unwrap_or_default()),
            end: end.map_or_else(
                || keys::prefix_end(&self.prefix),
                |end| self.key(end),
            ),
            reverse,
            rows: VecDeque::new(),
            read_ahead: 1,
            drained: false,
        };
        scan.fill(&*self.store, &self.undo, &mut self.held)?;
        gas::seek(
            self.gas,
            scan.rows.front().map(|(k, v)| gas::row_size(k, v)),
        )?;
        if self.iterators.len() >= MAX_ITERATORS {
            return Err(Error::undefined("reached iterator limit (32768)"));
        }
        self.iterators.push(scan);
        Ok(self.iterators.len() as u32 - 1)
    }

    /// Charges for the returned row again, as leaving it does in the Go node.
    fn next(&mut self, id: usize) -> Result<Option<Record>> {
        let row =
            self.iterators[id].next(&*self.store, &self.undo, &mut self.held)?;
        let Some((key, value)) = row else {
            return Ok(None);
        };
        gas::seek(self.gas, Some(gas::row_size(&key, &value)))?;
        Ok(Some((key[self.prefix.len()..].to_vec(), value)))
    }
}

pub(crate) struct HostStorage(FramePtr);
pub(crate) struct HostQuerier(FramePtr);

impl Storage for HostStorage {
    fn get(&self, key: &[u8]) -> BackendResult<Option<Vec<u8>>> {
        self.0.with(|frame| {
            let key = frame.key(key);
            Ok(GasKv::new(frame.store, frame.gas).get(&key)?)
        })
    }

    fn set(&mut self, key: &[u8], value: &[u8]) -> BackendResult<()> {
        self.0.with(|frame| {
            if key.is_empty() {
                return Err(Error::Panic("key is nil".into()));
            }
            frame.write(key, Some(value))
        })
    }

    fn remove(&mut self, key: &[u8]) -> BackendResult<()> {
        self.0.with(|frame| frame.write(key, None))
    }

    fn scan(
        &mut self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> BackendResult<u32> {
        self.0
            .with(|frame| frame.scan(start, end, order == Order::Descending))
    }

    fn next(&mut self, id: u32) -> BackendResult<Option<Record>> {
        let (result, gas) = self.0.with(|frame| match id as usize {
            index if index < frame.iterators.len() => {
                frame.next(index).map(Some)
            }
            _ => Ok(None),
        });
        let missing = || BackendError::iterator_does_not_exist(id);
        (result.and_then(|row| row.ok_or_else(missing)), gas)
    }
}

impl Querier for HostQuerier {
    fn query_raw(
        &self,
        request: &[u8],
        gas_limit: u64,
    ) -> BackendResult<SystemResult<ContractResult<Binary>>> {
        self.0.with(|frame| {
            let mut state = Overlay::new(&*frame.store as &dyn KvRead);
            frame.host.query_from_contract(
                &frame.ctx,
                &frame.contract,
                &mut state,
                frame.gas,
                request,
                gas_limit / gas::MULTIPLIER,
                frame.local,
            )
        })
    }

    fn module_kv_read(
        &self,
        request: &[u8],
        gas_limit: u64,
    ) -> BackendResult<Vec<u8>> {
        self.0.with(|frame| {
            crate::query::module_kv_read(
                &*frame.store,
                frame.gas,
                request,
                gas_limit / gas::MULTIPLIER,
            )
        })
    }
}

impl WasmHost {
    /// Calls a contract and charges its gas. The inner result is the
    /// contract's answer or the text of its failure.
    pub(crate) fn call<T: Decode>(
        &self,
        ctx: &Ctx,
        state: &mut State,
        contract: &[u8],
        checksum: &[u8],
        entry: Entry,
        msg: &[u8],
    ) -> Result<std::result::Result<Option<T>, String>> {
        let limit = gas::vm_limit(state.gas)?;
        let mut frame = Frame {
            host: self,
            ctx: ctx.clone(),
            contract: contract.to_vec(),
            prefix: keys::contract_store(contract),
            store: &mut *state.store,
            gas: &mut *state.gas,
            iterators: vec![],
            undo: Undo::new(),
            held: 0,
            local: matches!(entry, Entry::Query { local: true }),
            fatal: None,
        };
        let env = wire::to_json(&ctx.env(contract)?);
        let pointer = FramePtr::new(&mut frame);
        // As in Go, a caught panic is a failure of the contract. Every node runs
        // the same VM, so stopping here would stop them all.
        let ran = catch_unwind(AssertUnwindSafe(|| {
            self.run(pointer, checksum, entry, &env, msg, limit)
        }))
        .unwrap_or_else(|_| {
            let contract = address::encode(contract);
            eprintln!("Panic in the Wasm host, contract {contract}");
            Ok((Err("Caught panic".into()), 0))
        });
        if let Some(error) = frame.fatal {
            return Err(error);
        }
        let (result, mut used) = ran?;

        let result = result.and_then(|json| {
            let parse_gas = json.len() as u64 * gas::MULTIPLIER;
            if limit < used.saturating_add(parse_gas) {
                return Err(format!(
                    "insufficient gas left to deserialize contract execution result ({} bytes)",
                    json.len()
                ));
            }
            used += parse_gas;
            let outcome: Outcome<T> = gojson::from_slice(&json)?;
            if outcome.error.is_empty() {
                Ok(outcome.ok)
            } else {
                Err(outcome.error)
            }
        });
        gas::consume_vm(state.gas, used)?;
        Ok(result)
    }

    /// Returns the raw answer and the gas used inside the VM.
    fn run(
        &self,
        frame: FramePtr,
        checksum: &[u8],
        entry: Entry,
        env: &[u8],
        msg: &[u8],
        gas_limit: u64,
    ) -> Result<(std::result::Result<Vec<u8>, String>, u64)> {
        let backend = Backend {
            api: NibiApi,
            storage: HostStorage(frame),
            querier: HostQuerier(frame),
        };
        let options = InstanceOptions {
            gas_limit,
            print_debug: false,
        };
        let instance = Checksum::try_from(checksum).and_then(|checksum| {
            self.cache.get_instance(&checksum, backend, options)
        });
        let mut instance = match instance {
            Ok(instance) => instance,
            Err(error) => return Ok((Err(vm_error(error)?), 0)),
        };
        let result = match entry {
            Entry::Instantiate { info } => {
                call_instantiate_raw(&mut instance, env, info, msg)
            }
            Entry::Execute { info } => {
                call_execute_raw(&mut instance, env, info, msg)
            }
            Entry::Migrate => call_migrate_raw(&mut instance, env, msg),
            Entry::Sudo => call_sudo_raw(&mut instance, env, msg),
            Entry::Reply => call_reply_raw(&mut instance, env, msg),
            Entry::Query { .. } => call_query_raw(&mut instance, env, msg),
        };
        let result = match result {
            Ok(answer) => Ok(answer),
            Err(error) => Err(vm_error(error)?),
        };
        Ok((result, instance.create_gas_report().used_internally))
    }
}

/// The Go binding's text for a failure of the contract. A code file that is
/// missing, unreadable or damaged is this node's fault, and returns an error.
pub(crate) fn vm_error(error: VmError) -> Result<String> {
    match error {
        VmError::CacheErr { .. } | VmError::IntegrityErr { .. } => {
            Err(Error::Store(error.to_string()))
        }
        VmError::GasDepletion { .. } => Ok("Out of gas".into()),
        error => Ok(format!("Error calling the VM: {error}")),
    }
}

/// [`vm_error`] for an operation that fails with a registered error.
pub(crate) fn wrap_vm_error(code: &Code, error: VmError) -> Error {
    match vm_error(error) {
        Ok(text) => code.wrap(text),
        Err(fault) => fault,
    }
}

#[cfg(test)]
mod tests {
    use nibiru_node_types::MemStore;

    use super::*;

    /// Opens iterators between writes and reads them in turn. Each must return
    /// the store as it was when it was opened.
    #[test]
    fn iterators_keep_the_view_they_opened_with() {
        let mut store = MemStore::default();
        for i in (0..200u8).step_by(2) {
            store.set(&[1, i], &[i]).unwrap();
        }
        let (mut undo, mut held) = (Undo::new(), 0);
        let mut open: Vec<(Scan, Vec<Record>, Vec<Record>)> = vec![];
        for step in 0..=250u8 {
            if step % 10 == 0 {
                let reverse = step % 20 == 0;
                let rows = store.range(None, None, reverse).unwrap();
                let expected = rows.map(|row| row.unwrap()).collect();
                let scan = Scan {
                    index: open.len(),
                    start: vec![1],
                    end: vec![2],
                    reverse,
                    rows: VecDeque::new(),
                    read_ahead: 1,
                    drained: false,
                };
                open.push((scan, expected, vec![]));
            }
            for (key, value) in [
                ([1, step], None),
                ([1, step.wrapping_mul(37)], Some([255])),
                ([1, step ^ 1], Some([254])),
            ] {
                keep(&mut undo, &store, open.len(), &key).unwrap();
                match value {
                    Some(value) => store.set(&key, &value).unwrap(),
                    None => store.delete(&key).unwrap(),
                }
            }
            for (scan, _, seen) in &mut open {
                seen.extend(scan.next(&store, &undo, &mut held).unwrap());
            }
        }
        for (mut scan, expected, mut seen) in open {
            while let Some(row) = scan.next(&store, &undo, &mut held).unwrap() {
                seen.push(row);
            }
            assert_eq!(seen, expected, "iterator {}", scan.index);
        }
        assert_eq!(held, 0);
    }

    #[test]
    fn iterators_hold_few_bytes_of_large_rows() {
        let mut store = MemStore::default();
        for i in 0..100u8 {
            store.set(&[1, i], &vec![i; 1 << 20]).unwrap();
        }
        let mut held = 0;
        let mut scan = Scan {
            index: 0,
            start: vec![1],
            end: vec![2],
            reverse: false,
            rows: VecDeque::new(),
            read_ahead: 1,
            drained: false,
        };
        scan.fill(&store, &Undo::new(), &mut held).unwrap();
        assert_eq!(scan.rows.len(), 1);
        let mut count = 0;
        while scan
            .next(&store, &Undo::new(), &mut held)
            .unwrap()
            .is_some()
        {
            count += 1;
            assert!(held <= MAX_READ_AHEAD_BYTES + (1 << 20) + 2);
        }
        assert_eq!(count, 100);
    }
}
