//! Replays the Wasm VM calls of one Sai sweep from a Rust host: no cgo, no Go,
//! and state in ordered maps. Every response and gas number must equal the
//! Go node's, or the replay fails.
//!
//! The trace comes from `TestMemoryBaseline` with MB_TRACE set. Each call
//! starts from its own snapshot of the contract's state, so there is no shared
//! state and nothing to commit.

#[path = "../../../rust-replay/src/address.rs"]
mod address;
mod storage;

use std::cell::{Cell, RefCell};
use std::collections::{BTreeMap, HashSet};
use std::fs::File;
use std::io::{BufRead, BufReader};
use std::path::Path;
use std::rc::Rc;
use std::time::{Duration, Instant};

use address::NibiApi;
use anyhow::{bail, ensure, Context, Result};
use cosmwasm_vm::{
    call_execute_raw, call_query_raw, call_reply_raw, call_sudo_raw, Backend,
    BackendApi, BackendError, BackendResult, Cache, CacheOptions, Checksum,
    GasInfo, InstanceOptions, Querier, Size, Storage, VmError,
};
use nibiru_std::cw::{
    Binary, ContractResult, Order, Record, Response, SystemResult,
};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use storage::{MapStorage, MULTIPLIER};

type QueryResult = SystemResult<ContractResult<Binary>>;

#[derive(Deserialize)]
struct Call {
    parent: Option<usize>,
    checksum: String,
    entry: String,
    env: Binary,
    info: Option<Binary>,
    msg: Binary,
    gas_limit: u64,
    prefix_len: u64,
    storage: Vec<(Binary, Binary)>,
    queries: Vec<Query>,
    response: Option<Binary>,
    error: Option<String>,
    wasm_internal_gas: u64,
    wasm_external_gas: u64,
    deserialize_gas: u64,
}

#[derive(Deserialize)]
struct Query {
    request: Value,
    response: QueryResult,
    gas_used: u64,
    child: Option<usize>,
}

/// Time per part, in the Go benchmark's terms. Nested calls count in their own
/// parts, so the fields add up to `wall_ns`.
#[derive(Clone, Copy, Default, Serialize)]
struct Parts {
    wall_ns: u64,
    contract_ns: u64,
    json_ns: u64,
    get_ns: u64,
    write_ns: u64,
    iterate_ns: u64,
    query_ns: u64,
    api_ns: u64,
    crossings: u64,
}

#[derive(Default)]
struct Clock {
    enabled: bool,
    parts: Cell<Parts>,
    /// Callback time of the running call.
    callbacks: Cell<Duration>,
    /// Host time of the finished calls nested in the running one.
    nested: Cell<Duration>,
}

impl Clock {
    fn add(&self, update: impl FnOnce(&mut Parts)) {
        let mut parts = self.parts.get();
        update(&mut parts);
        self.parts.set(parts);
    }

    fn callback<T>(
        &self,
        part: fn(&mut Parts) -> &mut u64,
        run: impl FnOnce() -> T,
    ) -> T {
        if !self.enabled {
            return run();
        }
        let start = Instant::now();
        let out = run();
        let spent = start.elapsed();
        self.callbacks.set(self.callbacks.get() + spent);
        self.add(|p| {
            *part(p) += spent.as_nanos() as u64;
            p.crossings += 1;
        });
        out
    }
}

struct TimedStorage(MapStorage, Rc<Clock>);

impl Storage for TimedStorage {
    fn get(&self, key: &[u8]) -> BackendResult<Option<Vec<u8>>> {
        self.1.callback(|p| &mut p.get_ns, || self.0.get(key))
    }
    fn set(&mut self, key: &[u8], value: &[u8]) -> BackendResult<()> {
        self.1
            .callback(|p| &mut p.write_ns, || self.0.set(key, value))
    }
    fn remove(&mut self, key: &[u8]) -> BackendResult<()> {
        self.1.callback(|p| &mut p.write_ns, || self.0.remove(key))
    }
    fn scan(
        &mut self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> BackendResult<u32> {
        self.1
            .callback(|p| &mut p.iterate_ns, || self.0.scan(start, end, order))
    }
    fn next(&mut self, id: u32) -> BackendResult<Option<Record>> {
        self.1.callback(|p| &mut p.iterate_ns, || self.0.next(id))
    }
}

thread_local! {
    /// The running sweep's clock. The VM requires its API to be Copy and Send,
    /// so TimedApi cannot hold the clock itself.
    static CLOCK: RefCell<Rc<Clock>> = RefCell::default();
}

#[derive(Clone, Copy)]
struct TimedApi;

impl BackendApi for TimedApi {
    fn canonical_address(&self, human: &str) -> BackendResult<Vec<u8>> {
        CLOCK
            .with_borrow(Rc::clone)
            .callback(|p| &mut p.api_ns, || NibiApi.canonical_address(human))
    }
    fn human_address(&self, canonical: &[u8]) -> BackendResult<String> {
        CLOCK
            .with_borrow(Rc::clone)
            .callback(|p| &mut p.api_ns, || NibiApi.human_address(canonical))
    }
}

type HostCache = Cache<TimedApi, TimedStorage, ReplayQuerier>;

struct Run {
    cache: Rc<HostCache>,
    calls: Rc<Vec<Call>>,
    stores: RefCell<Vec<Option<MapStorage>>>,
    clock: Rc<Clock>,
}

struct ReplayQuerier {
    run: Rc<Run>,
    call: usize,
    next: Cell<usize>,
}

struct Outcome {
    query: Option<ContractResult<Binary>>,
    charge: u64,
}

impl Run {
    fn call(self: &Rc<Self>, id: usize) -> Result<Outcome> {
        let call = &self.calls[id];
        let checksum =
            Checksum::try_from(hex::decode(&call.checksum)?.as_slice())?;
        let storage = self.stores.borrow_mut()[id]
            .take()
            .context("a call ran twice")?;
        let backend = Backend {
            api: TimedApi,
            storage: TimedStorage(storage, self.clock.clone()),
            querier: ReplayQuerier {
                run: self.clone(),
                call: id,
                next: Cell::new(0),
            },
        };
        let outer_callbacks = self.clock.callbacks.take();
        let outer_nested = self.clock.nested.take();

        let started = Instant::now();
        // Encoding cost of a typed host. The VM gets the trace's exact bytes.
        let typed: (Value, Option<Value>) = (
            serde_json::from_slice(&call.env)?,
            call.info
                .as_ref()
                .map(|info| serde_json::from_slice(info))
                .transpose()?,
        );
        std::hint::black_box(serde_json::to_vec(&typed)?);
        let raw_started = Instant::now();
        let mut instance = self.cache.get_instance(
            &checksum,
            backend,
            InstanceOptions {
                gas_limit: call.gas_limit,
                print_debug: false,
            },
        )?;
        let (env, msg) = (call.env.as_slice(), call.msg.as_slice());
        let result = match call.entry.as_str() {
            "execute" => {
                let info = call.info.as_ref().context("missing info")?;
                call_execute_raw(&mut instance, env, info, msg)
            }
            "sudo" => call_sudo_raw(&mut instance, env, msg),
            "reply" => call_reply_raw(&mut instance, env, msg),
            "query" => call_query_raw(&mut instance, env, msg),
            other => bail!("entry point {other} is not part of a sweep"),
        };
        let gas = instance.create_gas_report();
        let backend = instance.recycle().context("no backend")?;
        let raw = raw_started.elapsed();
        let query: Option<ContractResult<Binary>> =
            match (&result, call.entry.as_str()) {
                (Ok(bytes), "query") => Some(serde_json::from_slice(bytes)?),
                (Err(error), "query") => {
                    Some(ContractResult::Err(error.to_string()))
                }
                (Ok(bytes), _) => {
                    let typed: ContractResult<Response<Value>> =
                        serde_json::from_slice(bytes)?;
                    std::hint::black_box(typed);
                    None
                }
                (Err(_), _) => None,
            };
        let host = started.elapsed();

        let callbacks = self.clock.callbacks.replace(outer_callbacks);
        self.clock.nested.set(outer_nested + host);
        self.clock.add(|p| {
            p.contract_ns += (raw - callbacks).as_nanos() as u64;
            p.json_ns += (host - raw).as_nanos() as u64;
        });

        ensure!(
            backend.querier.next.get() == call.queries.len(),
            "call {id}: query count differs"
        );
        match (&result, &call.response, &call.error) {
            (Ok(got), Some(want), None) if got == want.as_slice() => {}
            (Err(got), None, Some(want)) if go_error(got) == *want => {}
            _ => {
                bail!("call {id} ({}): the result differs from Go", call.entry)
            }
        }
        ensure!(
            (gas.used_internally, gas.used_externally)
                == (call.wasm_internal_gas, call.wasm_external_gas),
            "call {id}: gas {} + {} differs from Go's {} + {}",
            gas.used_internally,
            gas.used_externally,
            call.wasm_internal_gas,
            call.wasm_external_gas
        );
        let internal = gas.used_internally + call.deserialize_gas;
        Ok(Outcome {
            query,
            charge: gas.used_externally + internal / MULTIPLIER * MULTIPLIER,
        })
    }
}

fn go_error(error: &VmError) -> String {
    match error {
        VmError::GasDepletion { .. } => "Out of gas".to_string(),
        _ => error.to_string(),
    }
}

impl ReplayQuerier {
    fn answer(&self, request: &[u8]) -> Result<(QueryResult, u64)> {
        let index = self.next.replace(self.next.get() + 1);
        let query = self.run.calls[self.call]
            .queries
            .get(index)
            .context("unexpected query")?;
        let request: Value = serde_json::from_slice(request)?;
        ensure!(request == query.request, "query {index} differs");
        let Some(child) = query.child else {
            // A bank or other native query: the recorded answer, at no cost.
            return Ok((query.response.clone(), query.gas_used));
        };
        let outcome = self.run.call(child)?;
        // Go wraps a failed smart query in an error that it then redacts.
        let result = match outcome.query.context("child is not a query")? {
            ContractResult::Err(_) => {
                ContractResult::Err("codespace: wasm, code: 9".to_string())
            }
            ok => ok,
        };
        let result = SystemResult::Ok(result);
        ensure!(result == query.response, "query {index}: answer differs");
        ensure!(
            outcome.charge <= query.gas_used,
            "query {index}: child gas exceeds Go's"
        );
        Ok((result, query.gas_used))
    }
}

impl Querier for ReplayQuerier {
    fn query_raw(&self, request: &[u8], _: u64) -> BackendResult<QueryResult> {
        let clock = &self.run.clock;
        let nested = clock.nested.get();
        let answer =
            clock.callback(|p| &mut p.query_ns, || self.answer(request));
        let nested = clock.nested.get() - nested;
        if clock.enabled {
            // Nested VM calls have their own parts.
            clock.add(|p| p.query_ns -= nested.as_nanos() as u64);
        }
        match answer {
            Ok((response, gas)) => {
                (Ok(response), GasInfo::with_externally_used(gas))
            }
            Err(error) => (
                Err(BackendError::unknown(format!("{error:#}"))),
                GasInfo::free(),
            ),
        }
    }
}

fn sweep(
    cache: &Rc<HostCache>,
    calls: &Rc<Vec<Call>>,
    timed: bool,
) -> Result<Parts> {
    let stores = calls.iter().map(|call| {
        let rows: BTreeMap<_, _> = call
            .storage
            .iter()
            .map(|(k, v)| (k.to_vec(), v.to_vec()))
            .collect();
        Some(MapStorage::new(rows, call.prefix_len))
    });
    let run = Rc::new(Run {
        cache: cache.clone(),
        calls: calls.clone(),
        stores: RefCell::new(stores.collect()),
        clock: Rc::new(Clock {
            enabled: timed,
            ..Clock::default()
        }),
    });
    CLOCK.set(run.clock.clone());
    let mut wall = Duration::ZERO;
    for id in 0..calls.len() {
        if calls[id].parent.is_none() {
            run.clock.nested.take();
            run.call(id)?;
            wall += run.clock.nested.get();
        }
    }
    ensure!(
        run.stores.borrow().iter().all(Option::is_none),
        "a recorded call never ran"
    );
    let mut parts = run.clock.parts.get();
    parts.wall_ns = wall.as_nanos() as u64;
    Ok(parts)
}

fn main() -> Result<()> {
    let args: Vec<_> = std::env::args().collect();
    let [_, dir, cache_dir, warmups, samples] = args.as_slice() else {
        bail!("usage: rust-host TRACE_DIR CACHE_DIR WARMUPS SAMPLES");
    };
    let (warmups, samples): (usize, usize) =
        (warmups.parse()?, samples.parse()?);
    let dir = Path::new(dir);
    let calls = BufReader::new(File::open(dir.join("trace.jsonl"))?)
        .lines()
        .map(|line| Ok(serde_json::from_str(&line?)?))
        .collect::<Result<Vec<Call>>>()?;
    let calls = Rc::new(calls);
    let capabilities =
        "iterator,staking,stargate,cosmwasm_1_1,cosmwasm_1_2,cosmwasm_1_3,cosmwasm_1_4";
    // The cache holds native code, so CACHE_DIR must be private to this run.
    let cache = Rc::new(unsafe {
        HostCache::new(CacheOptions::new(
            cache_dir,
            capabilities
                .split(',')
                .map(str::to_owned)
                .collect::<HashSet<String>>(),
            Size::mebi(100),
            Size::mebi(32),
        ))?
    });
    for entry in std::fs::read_dir(dir.join("wasm"))? {
        let checksum =
            cache.store_code(&std::fs::read(entry?.path())?, true, true)?;
        cache.pin(&checksum)?;
    }
    // Alternate the timed and untimed variants, as the Go benchmark does.
    let mut results: [Vec<Parts>; 2] = Default::default();
    for round in 0..warmups + samples {
        for i in 0..2 {
            let timed = (round + i) % 2 == 1;
            let parts = sweep(&cache, &calls, timed)?;
            if round >= warmups {
                results[usize::from(timed)].push(parts);
            }
        }
    }
    let [untimed, timed] = results;
    println!(
        "{}",
        serde_json::json!({
            "calls": calls.len(), "rust-memory": untimed, "rust-memory+timer": timed,
        })
    );
    Ok(())
}
