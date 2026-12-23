//! Replays the Wasm VM calls of one Sai sweep from a Rust host: no cgo, no Go,
//! and state in ordered maps. Every response and gas number must equal the
//! Go node's, or the replay fails.
//!
//! The trace comes from `TestMemoryBaseline`, which also asks for each sample. Each call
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
    Binary, ContractResult, Env, MessageInfo, Order, Record, Reply, Response,
    SystemResult,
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

/// What a host holds before a call, decoded outside the timed section.
struct Input {
    env: Env,
    info: Option<MessageInfo>,
    reply: Option<Reply>,
}

impl Input {
    fn decode(call: &Call) -> Result<Self> {
        Ok(Self {
            env: serde_json::from_slice(&call.env)?,
            info: match &call.info {
                Some(info) => serde_json::from_slice(info)?,
                None => None,
            },
            reply: match call.entry.as_str() {
                "reply" => Some(serde_json::from_slice(&call.msg)?),
                _ => None,
            },
        })
    }

    fn encode(&self) -> Result<[Vec<u8>; 3]> {
        Ok([
            serde_json::to_vec(&self.env)?,
            serde_json::to_vec(&self.info)?,
            serde_json::to_vec(&self.reply)?,
        ])
    }
}

/// Time per part, in the Go benchmark's terms. Nested calls count in their own
/// parts, so the times add up to the wall time.
#[derive(Clone, Copy, Default, Serialize)]
#[serde(rename_all = "PascalCase")]
struct Parts {
    contract: u64,
    #[serde(rename = "JSON")]
    json: u64,
    get: u64,
    write: u64,
    iterate: u64,
    query: u64,
    #[serde(rename = "API")]
    api: u64,
    crossings: u64,
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Elapsed {
    wall: u64,
    #[serde(rename = "CPU")]
    cpu: u64,
}

/// `mbSample` of the Go benchmark, in nanoseconds.
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Sample {
    block: Elapsed,
    parts: Parts,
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
        self.1.callback(|p| &mut p.get, || self.0.get(key))
    }
    fn set(&mut self, key: &[u8], value: &[u8]) -> BackendResult<()> {
        self.1.callback(|p| &mut p.write, || self.0.set(key, value))
    }
    fn remove(&mut self, key: &[u8]) -> BackendResult<()> {
        self.1.callback(|p| &mut p.write, || self.0.remove(key))
    }
    fn scan(
        &mut self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> BackendResult<u32> {
        self.1
            .callback(|p| &mut p.iterate, || self.0.scan(start, end, order))
    }
    fn next(&mut self, id: u32) -> BackendResult<Option<Record>> {
        self.1.callback(|p| &mut p.iterate, || self.0.next(id))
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
            .callback(|p| &mut p.api, || NibiApi.canonical_address(human))
    }
    fn human_address(&self, canonical: &[u8]) -> BackendResult<String> {
        CLOCK
            .with_borrow(Rc::clone)
            .callback(|p| &mut p.api, || NibiApi.human_address(canonical))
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

        let input = Input::decode(call)?;
        let started = Instant::now();
        // Encoding cost of a typed host. The VM gets the trace's exact bytes.
        std::hint::black_box(input.encode()?);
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
            p.contract += (raw - callbacks).as_nanos() as u64;
            p.json += (host - raw).as_nanos() as u64;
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
        let answer = clock.callback(|p| &mut p.query, || self.answer(request));
        let nested = clock.nested.get() - nested;
        if clock.enabled {
            // Nested VM calls have their own parts.
            clock.add(|p| p.query -= nested.as_nanos() as u64);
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

/// CPU time of this thread, which runs the whole replay.
fn cpu_ns() -> Result<u64> {
    let stat = std::fs::read_to_string("/proc/thread-self/schedstat")?;
    Ok(stat.split(' ').next().context("empty schedstat")?.parse()?)
}

fn sweep(
    cache: &Rc<HostCache>,
    calls: &Rc<Vec<Call>>,
    timed: bool,
) -> Result<Sample> {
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
    let cpu = cpu_ns()?;
    for id in 0..calls.len() {
        if calls[id].parent.is_none() {
            run.clock.nested.take();
            run.call(id)?;
            wall += run.clock.nested.get();
        }
    }
    let cpu = cpu_ns()? - cpu;
    ensure!(
        run.stores.borrow().iter().all(Option::is_none),
        "a recorded call never ran"
    );
    let mut parts = run.clock.parts.get();
    if !timed {
        parts = Parts::default(); // without callback times the split is wrong
    }
    let wall = wall.as_nanos() as u64;
    Ok(Sample {
        block: Elapsed { wall, cpu },
        parts,
    })
}

fn main() -> Result<()> {
    let args: Vec<_> = std::env::args().collect();
    let [_, dir, cache_dir] = args.as_slice() else {
        bail!("usage: rust-host TRACE_DIR CACHE_DIR");
    };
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
    // One sample for each line on stdin: "true" with part timers, or "false".
    for line in std::io::stdin().lock().lines() {
        let sample = sweep(&cache, &calls, line?.parse()?)?;
        println!("{}", serde_json::to_string(&sample)?);
    }
    Ok(())
}
