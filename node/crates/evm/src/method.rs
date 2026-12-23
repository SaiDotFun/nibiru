//! What Nibiru's stateful precompiles share: parsing a call, the rules for who
//! may change state, how failures reach the caller, and events as EVM logs.

use crate::abi::{self, Type, Value};
use crate::exec::Evm;
use crate::journal::EVM_MODULE;
use crate::layout;
use crate::precompile::{PrecompileCall, PrecompileOutput};
use crate::wasm::WasmState;
use nibiru_node_fees::{self as fees, GasKv, TxGas};
use nibiru_node_store::store_key;
use nibiru_node_types::{
    Error, Event, GasMeter, KvRead, KvWrite, RecordIter, Result,
};
use revm::context_interface::JournalTr;
use revm::primitives::{hex, keccak256, Address, Log, LogData, B256};

pub(crate) enum Fail {
    /// Returned to the caller as `Error(string)`.
    Reason(String),
    /// Where Go panics and recovers: the caller gets no data.
    Silent(String),
    Node(Error),
}
pub(crate) type Outcome<T> = std::result::Result<T, Fail>;

impl From<String> for Fail {
    fn from(s: String) -> Self {
        Fail::Reason(s)
    }
}
impl From<Error> for Fail {
    fn from(e: Error) -> Self {
        match e {
            Error::OutOfGas { .. } => Fail::Silent("out of gas".into()),
            e => Fail::Node(e),
        }
    }
}
impl From<fees::Error> for Fail {
    fn from(e: fees::Error) -> Self {
        match e {
            fees::Error::Node(e) => e.into(),
            // The code of a recovered panic, such as a balance over 256 bits.
            fees::Error::Abci {
                code: 111_222, log, ..
            } => {
                let text = log.strip_suffix(": panic").unwrap_or(&log);
                Fail::Silent(format!("unexpected panic in precompile: {text}"))
            }
            e => Fail::Reason(e.to_string()),
        }
    }
}

pub(crate) trait Context<T> {
    /// `fmt.Errorf("prefix: %w", err)`.
    fn context(self, prefix: impl FnOnce() -> String) -> Outcome<T>;
}
impl<T, E: Into<Fail>> Context<T> for std::result::Result<T, E> {
    fn context(self, prefix: impl FnOnce() -> String) -> Outcome<T> {
        self.map_err(|e| match e.into() {
            Fail::Reason(s) => Fail::Reason(format!("{}: {s}", prefix())),
            other => other,
        })
    }
}

/// One method of precompile `P`.
pub(crate) struct Method<P> {
    pub signature: &'static str,
    pub args: &'static [Type],
    pub mutates: bool,
    pub run: fn(&mut Run<'_, '_, P>, Vec<Value>) -> Outcome<Vec<u8>>,
}

impl<P> Method<P> {
    fn name(&self) -> &'static str {
        self.signature.split('(').next().unwrap_or_default()
    }
}

/// A call in progress. `P` is what the precompile itself was built with.
pub(crate) struct Run<'r, 'e, P> {
    pub evm: &'r mut Evm<'e>,
    pub call: &'r PrecompileCall,
    pub gas: TxGas,
    pub with: &'r P,
    /// The evm module's account record before the first contract call. In Go,
    /// the bank steps after that call still read this one.
    module_before: Option<Vec<u8>>,
}

/// The state, but with an earlier record at one key.
struct Earlier<'a> {
    store: &'a mut dyn KvWrite,
    key: Vec<u8>,
    record: Option<&'a Vec<u8>>,
}

impl KvRead for Earlier<'_> {
    fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>> {
        match self.record {
            Some(record) if self.key == key => Ok(Some(record.clone())),
            _ => self.store.get(key),
        }
    }
    fn range<'b>(
        &'b self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        reverse: bool,
    ) -> Result<RecordIter<'b>> {
        self.store.range(start, end, reverse)
    }
}

impl KvWrite for Earlier<'_> {
    fn set(&mut self, key: &[u8], value: &[u8]) -> Result<()> {
        self.store.set(key, value)
    }
    fn delete(&mut self, key: &[u8]) -> Result<()> {
        self.store.delete(key)
    }
}

fn module_key() -> Vec<u8> {
    store_key("acc", &[&[1], &EVM_MODULE[..]].concat())
}

/// Whose errors name the method.
#[derive(Clone, Copy, PartialEq)]
pub(crate) enum Naming {
    All,
    Queries,
    /// Such a precompile also returns no data when a call sends value.
    Never,
}

/// `go_name` is the Go type, which errors mention.
pub(crate) fn run<P>(
    evm: &mut Evm<'_>,
    call: &PrecompileCall,
    with: &P,
    address: Address,
    go_name: &str,
    naming: Naming,
    methods: &[Method<P>],
) -> Result<PrecompileOutput> {
    let failed = |output: Vec<u8>, e: String| {
        Ok(PrecompileOutput {
            output: output.into(),
            gas_used: 0,
            error: Some(format!(
                "precompile error: failed to run {go_name}: {e}"
            )),
        })
    };
    let (method, args) = match parse(methods, &call.input, evm.limit_abi) {
        Ok(m) => m,
        Err(e) => return failed(vec![], e),
    };
    let first_event = evm.state().events.len();
    let mut run = Run {
        evm,
        call,
        gas: TxGas::finite(call.gas_limit),
        with,
        module_before: None,
    };
    let result = run
        .guard(method.name(), method.mutates)
        .map_err(|e| match e {
            Fail::Reason(e) if naming == Naming::Never => Fail::Silent(e),
            e => e,
        })
        .and_then(|()| (method.run)(&mut run, args));
    let gas_used = run.gas.used();
    match result {
        Ok(output) => {
            if method.mutates {
                log_events(evm, first_event, address);
            }
            Ok(PrecompileOutput {
                output: output.into(),
                gas_used,
                error: None,
            })
        }
        Err(Fail::Reason(e)) => {
            let named = match naming {
                Naming::All => true,
                Naming::Queries => !method.mutates,
                Naming::Never => false,
            };
            let e = if named {
                format!("{} method called: {e}", method.name())
            } else {
                e
            };
            failed(abi::revert(&e), e)
        }
        Err(Fail::Silent(e)) => failed(vec![], e),
        Err(Fail::Node(e)) => Err(e),
    }
}

fn parse<'m, P>(
    methods: &'m [Method<P>],
    input: &[u8],
    bounded: bool,
) -> std::result::Result<(&'m Method<P>, Vec<Value>), String> {
    let Some((id, data)) = input.split_at_checked(4) else {
        return Err(format!(
            "input \"\nbytesAsHex: {}\" too short to extract method ID (less than 4 bytes)",
            hex::encode(input)
        ));
    };
    let method = methods.iter().find(|m| abi::selector(m.signature) == id).ok_or_else(|| {
        format!(
            "unable to parse ABI method by its 4-byte ID: no method with id: 0x{}",
            hex::encode(id)
        )
    })?;
    if bounded {
        abi::check_budget(method.args, data)?;
    }
    let args = abi::decode(method.args, data)
        .map_err(|e| format!("unable to unpack input args: {e}"))?;
    Ok((method, args))
}

/// Repeats Cosmos events as EVM logs, for tools that read only those.
fn log_events(evm: &mut Evm<'_>, first: usize, address: Address) {
    let sdb = evm.state();
    let logs: Vec<Log> = sdb.events[first..]
        .iter()
        .map(|e| abci_log(e, address))
        .collect();
    logs.into_iter().for_each(|l| sdb.log(l));
}

fn abci_log(event: &Event, address: Address) -> Log {
    let mut json = format!("{{\"eventType\":\"{}\"", event.kind);
    let mut seen = vec!["eventType"];
    for (key, value) in &event.attributes {
        if !seen.contains(&key.as_str()) {
            seen.push(key);
            json.push_str(&format!(",\"{key}\":\"{value}\""));
        }
    }
    json.push('}');
    let topics: Vec<B256> = vec![
        keccak256("AbciEvent(string,string)"),
        keccak256(event.kind.as_bytes()),
    ];
    let data = abi::encode(&[None], &[abi::bytes_tail(json.as_bytes())]);
    Log {
        address,
        data: LogData::new_unchecked(topics, data.into()),
    }
}

pub(crate) fn take<const N: usize>(args: Vec<Value>) -> [Value; N] {
    args.try_into()
        .unwrap_or_else(|_| unreachable!("decoded from this method's types"))
}

impl<P> Run<'_, '_, P> {
    fn guard(&self, name: &str, mutates: bool) -> Outcome<()> {
        Err(Fail::Reason(if !mutates {
            if self.call.value.is_zero() {
                return Ok(());
            }
            format!(
                "funds (wei value) must not be expended calling a query function; received wei value {}",
                self.call.value
            )
        } else if self.call.read_only {
            format!("method {name} cannot be called in a read-only context (e.g. staticcall)")
        } else if self.evm.module_is_caller {
            format!("method {name} is disabled during EVM-originated contract callback")
        } else {
            return Ok(());
        }))
    }

    /// The state, with every operation charged to this call.
    pub fn kv(&mut self) -> GasKv<'_> {
        GasKv::new(&mut self.evm.ctx.journaled_state.store, &mut self.gas)
    }

    /// Runs a bank step on the state that Go's bank would read.
    pub fn bank_step<T>(&mut self, step: impl FnOnce(&mut GasKv<'_>) -> T) -> T {
        let mut store = Earlier {
            store: &mut self.evm.ctx.journaled_state.store,
            key: module_key(),
            record: self.module_before.as_ref(),
        };
        step(&mut GasKv::new(&mut store, &mut self.gas))
    }

    /// Call this before a contract call.
    pub fn keep_module_account(&mut self) -> Result<()> {
        if self.module_before.is_none() {
            let store = &self.evm.ctx.journaled_state.store;
            self.module_before = store.get(&module_key())?;
        }
        Ok(())
    }

    /// What a contract called from here may use.
    pub fn wasm_state(&mut self) -> WasmState<'_> {
        let block = self.evm.block;
        let sdb = &mut self.evm.ctx.journaled_state;
        WasmState {
            block,
            store: &mut sdb.store,
            gas: &mut self.gas,
            events: &mut sdb.events,
        }
    }

    pub fn emit(&mut self, events: Vec<Event>) {
        self.evm.state().events.extend(events);
    }

    /// `ResolveBankAddr`.
    pub fn bank_address(&mut self, addr: &[u8]) -> Outcome<Vec<u8>> {
        if addr.len() != 20 {
            return Ok(addr.to_vec());
        }
        let registry = self.evm.ctx.journaled_state.alias_registry.clone();
        Ok(layout::bank_address(
            &self.kv(),
            registry.as_deref(),
            Address::from_slice(addr),
        )?)
    }
}
