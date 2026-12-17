mod address;
mod storage;

use std::cell::RefCell;
use std::collections::{BTreeMap, HashSet};
use std::fs::{self, File};
use std::io::{self, BufRead, BufReader, Write};
use std::path::{Path, PathBuf};
use std::rc::Rc;
use std::time::{Duration, Instant};

use address::NibiApi;
use anyhow::{bail, ensure, Context, Result};
use cosmwasm_std::{
    Binary, ContractResult, Env, MessageInfo, Reply, Response, SystemResult,
};
use cosmwasm_vm::{
    call_execute_raw, call_instantiate_raw, call_migrate_raw, call_query_raw,
    call_reply_raw, call_sudo_raw, Backend, BackendError, BackendResult, Cache,
    CacheOptions, Checksum, GasInfo, InstanceOptions, Querier, Size, VmError,
};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use storage::{MapStorage, StorageMode, MULTIPLIER};

type QueryResult = SystemResult<ContractResult<Binary>>;
type ReplayCache = Cache<NibiApi, MapStorage, ReplayQuerier>;

#[derive(Deserialize)]
struct Call {
    schema: String,
    id: usize,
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

struct HostInput {
    env: Env,
    info: Option<MessageInfo>,
    reply: Option<Reply>,
}

impl HostInput {
    fn decode(call: &Call) -> Result<Self> {
        Ok(Self {
            env: serde_json::from_slice(call.env.as_slice())?,
            info: call
                .info
                .as_ref()
                .map(|info| serde_json::from_slice(info.as_slice()))
                .transpose()?,
            reply: (call.entry == "reply")
                .then(|| serde_json::from_slice(call.msg.as_slice()))
                .transpose()?,
        })
    }
}

#[derive(Clone, Copy, Default)]
struct CallTiming {
    raw: Duration,
    host: Duration,
}

#[derive(Deserialize)]
struct Query {
    request: Value,
    response: QueryResult,
    gas_limit: u64,
    gas_used: u64,
    child: Option<usize>,
}

struct Run {
    cache: Rc<ReplayCache>,
    calls: Rc<Vec<Call>>,
    stores: RefCell<Vec<Option<MapStorage>>>,
    times: RefCell<Vec<CallTiming>>,
    inputs: Vec<HostInput>,
    mismatches: RefCell<Vec<String>>,
    mode: StorageMode,
}

struct ReplayQuerier {
    run: Rc<Run>,
    call_id: usize,
    next: RefCell<usize>,
}

struct Outcome {
    result: Result<Vec<u8>, VmError>,
    query_result: Option<ContractResult<Binary>>,
    internal: u64,
    external: u64,
}

impl Run {
    fn mismatch(&self, id: usize, detail: impl std::fmt::Display) {
        self.mismatches
            .borrow_mut()
            .push(format!("call {id} ({}): {detail}", self.calls[id].entry));
    }

    fn call(self: &Rc<Self>, id: usize) -> Result<Outcome> {
        let call = &self.calls[id];
        let store = self.stores.borrow_mut()[id]
            .take()
            .context("call repeated")?;
        let checksum =
            Checksum::try_from(hex::decode(&call.checksum)?.as_slice())?;
        let backend = Backend {
            api: NibiApi,
            storage: store,
            querier: ReplayQuerier {
                run: self.clone(),
                call_id: id,
                next: RefCell::new(0),
            },
        };
        let config = InstanceOptions {
            gas_limit: call.gas_limit,
            print_debug: false,
        };

        let input = &self.inputs[id];
        let started = Instant::now();
        // Price typed encoding, then use the trace's exact wire bytes for the
        // VM call. Rust and Go can differ in escaping and omitted null fields.
        let encoded = (
            serde_json::to_vec(&input.env)?,
            input.info.as_ref().map(serde_json::to_vec).transpose()?,
            input.reply.as_ref().map(serde_json::to_vec).transpose()?,
        );
        std::hint::black_box(&encoded);
        let env = call.env.as_slice();
        let info = call.info.as_ref().map(Binary::as_slice);
        let msg = call.msg.as_slice();
        let raw_started = Instant::now();
        let mut instance =
            self.cache.get_instance(&checksum, backend, config)?;
        let result = match call.entry.as_str() {
            "instantiate" => call_instantiate_raw(
                &mut instance,
                env,
                info.context("missing info")?,
                msg,
            ),
            "execute" => call_execute_raw(
                &mut instance,
                env,
                info.context("missing info")?,
                msg,
            ),
            "migrate" => call_migrate_raw(&mut instance, env, msg),
            "sudo" => call_sudo_raw(&mut instance, env, msg),
            "reply" => call_reply_raw(&mut instance, env, msg),
            "query" => call_query_raw(&mut instance, env, msg),
            other => bail!("unknown entry point {other}"),
        };
        let report = instance.create_gas_report();
        let mut backend =
            instance.recycle().context("missing instance backend")?;
        // Go closes its per-call iterators before returning from the raw call.
        backend.storage.close_iterators();
        let raw = raw_started.elapsed();
        let (query_result, response) = match (&result, call.entry.as_str()) {
            (Ok(bytes), "query") => (Some(serde_json::from_slice(bytes)?), None),
            (Ok(bytes), _) => {
                let typed: ContractResult<Response<Value>> =
                    serde_json::from_slice(bytes)?;
                (None, Some(typed))
            }
            (Err(error), "query") => {
                (Some(ContractResult::Err(error.to_string())), None)
            }
            (Err(_), _) => (None, None),
        };
        std::hint::black_box(&response);
        self.times.borrow_mut()[id] = CallTiming {
            raw,
            host: started.elapsed(),
        };
        let consumed = *backend.querier.next.borrow();
        if consumed != call.queries.len() {
            self.mismatch(
                id,
                format!(
                    "consumed {consumed} queries, expected {}",
                    call.queries.len()
                ),
            );
        }
        match (&result, &call.response, &call.error) {
            (Ok(bytes), Some(expected), None)
                if bytes == expected.as_slice() => {}
            (Err(error), None, Some(expected))
                if go_vm_error(error) == *expected => {}
            (Ok(bytes), _, _) => self.mismatch(
                id,
                format!(
                    "response mismatch, expected {:?}, got {}",
                    call.response.as_ref().map(Binary::to_base64),
                    Binary::from(bytes.as_slice()).to_base64()
                ),
            ),
            (Err(error), _, _) => self.mismatch(
                id,
                format!(
                    "VM error mismatch, expected {:?}, got {error}",
                    call.error
                ),
            ),
        }
        if matches!(self.mode, StorageMode::Fair) {
            if report.used_internally != call.wasm_internal_gas {
                self.mismatch(
                    id,
                    format!(
                        "internal gas {}, expected {}",
                        report.used_internally, call.wasm_internal_gas
                    ),
                );
            }
            if report.used_externally != call.wasm_external_gas {
                self.mismatch(
                    id,
                    format!(
                        "external gas {}, expected {}",
                        report.used_externally, call.wasm_external_gas
                    ),
                );
            }
        }
        Ok(Outcome {
            result,
            query_result,
            internal: report.used_internally,
            external: report.used_externally,
        })
    }
}

impl ReplayQuerier {
    fn replay(
        &self,
        request: &[u8],
        gas_limit: u64,
    ) -> Result<(QueryResult, u64)> {
        let id = self.call_id;
        let index = self.next.replace_with(|next| *next + 1);
        let query = self.run.calls[id]
            .queries
            .get(index)
            .context("unexpected query")?;
        let request: Value = serde_json::from_slice(request)?;
        ensure!(
            request == query.request,
            "query {index}: expected {}, got {request}",
            query.request
        );
        if matches!(self.run.mode, StorageMode::Fair)
            && gas_limit != query.gas_limit
        {
            self.run.mismatch(
                id,
                format!(
                    "query {index}: gas limit {gas_limit}, expected {}",
                    query.gas_limit
                ),
            );
        }

        let response = if let Some(child) = query.child {
            let target = request
                .pointer("/wasm/smart/contract_addr")
                .context("child without smart query")?;
            let msg: Binary = serde_json::from_value(
                request
                    .pointer("/wasm/smart/msg")
                    .context("missing smart message")?
                    .clone(),
            )?;
            let call = &self.run.calls[child];
            ensure!(
                target.as_str()
                    == Some(
                        self.run.inputs[child].env.contract.address.as_str()
                    )
                    && call.msg == msg,
                "smart query target or message differs from child {child}"
            );
            let outcome = self.run.call(child)?;
            let result = outcome
                .query_result
                .context("child did not return a query result")?;
            // QuerySmart wraps VM errors in wasm/9, which QueryHandler redacts.
            let result = match result {
                ContractResult::Err(_) => {
                    ContractResult::Err("codespace: wasm, code: 9".to_string())
                }
                ok => ok,
            };
            let result = SystemResult::Ok(result);
            if result != query.response {
                self.run.mismatch(
                    id,
                    format!("query {index}: child {child} response mismatch"),
                );
            }

            let go_vm_gas = child_charge(
                call.wasm_internal_gas,
                call.wasm_external_gas,
                call.deserialize_gas,
            );
            let replay_deserialization = match (&outcome.result, &call.response)
            {
                (Ok(actual), Some(expected))
                    if actual.len() == expected.len() =>
                {
                    call.deserialize_gas
                }
                _ => 0,
            };
            let vm_gas = child_charge(
                outcome.internal,
                outcome.external,
                replay_deserialization,
            );
            let keeper_gas = query
                .gas_used
                .checked_sub(go_vm_gas)
                .context("child charge exceeds recorded query gas")?;
            (result, keeper_gas + vm_gas)
        } else {
            ensure!(
                request.get("wasm").is_none(),
                "query {index}: contract query lacks a runnable child"
            );
            (query.response.clone(), query.gas_used)
        };
        Ok(response)
    }
}

fn go_vm_error(error: &VmError) -> String {
    match error {
        VmError::GasDepletion { .. } => "Out of gas".to_string(),
        _ => error.to_string(),
    }
}

fn child_charge(internal: u64, external: u64, deserialize: u64) -> u64 {
    external + (internal + deserialize) / MULTIPLIER * MULTIPLIER
}

impl Querier for ReplayQuerier {
    fn query_raw(
        &self,
        request: &[u8],
        gas_limit: u64,
    ) -> BackendResult<QueryResult> {
        match self.replay(request, gas_limit) {
            Ok((response, used)) => {
                (Ok(response), GasInfo::with_externally_used(used))
            }
            Err(err) => {
                self.run.mismatch(self.call_id, format!("{err:#}"));
                (Err(BackendError::unknown(err.to_string())), GasInfo::free())
            }
        }
    }
}

#[derive(Default, Serialize)]
struct Timing {
    total_ns: u64,
    entry_ns: BTreeMap<String, u64>,
}

impl Timing {
    fn add(&mut self, entry: &str, ns: u64) {
        self.total_ns += ns;
        *self.entry_ns.entry(entry.to_string()).or_default() += ns;
    }
}

#[derive(Default, Serialize)]
struct SweepTiming {
    #[serde(flatten)]
    raw: Timing,
    host: Timing,
}

fn time_sweep(
    cache: Rc<ReplayCache>,
    calls: Rc<Vec<Call>>,
    mode: StorageMode,
) -> Result<SweepTiming> {
    let run = Rc::new(Run {
        cache,
        stores: RefCell::new(
            calls
                .iter()
                .map(|call| {
                    Some(MapStorage::new(
                        call.storage
                            .iter()
                            .map(|(k, v)| (k.to_vec(), v.to_vec()))
                            .collect(),
                        call.prefix_len,
                        mode,
                    ))
                })
                .collect(),
        ),
        times: RefCell::new(vec![CallTiming::default(); calls.len()]),
        inputs: calls.iter().map(HostInput::decode).collect::<Result<_>>()?,
        mismatches: RefCell::default(),
        calls: calls.clone(),
        mode,
    });
    for call in calls.iter().filter(|call| call.parent.is_none()) {
        if let Err(error) = run.call(call.id) {
            run.mismatch(call.id, error);
        }
    }

    let mut exclusive = run.times.borrow().clone();
    for call in calls.iter() {
        if let Some(parent) = call.parent {
            let child = run.times.borrow()[call.id].host;
            exclusive[parent].raw = exclusive[parent]
                .raw
                .checked_sub(child)
                .context("child host span exceeds parent raw span")?;
            exclusive[parent].host =
                exclusive[parent]
                    .host
                    .checked_sub(child)
                    .context("child host span exceeds parent host span")?;
        }
        if run.stores.borrow()[call.id].is_some() {
            run.mismatch(call.id, "call was never reached");
        }
    }
    let mismatches = run.mismatches.borrow();
    for mismatch in mismatches.iter() {
        eprintln!("{mismatch}");
    }
    ensure!(
        mismatches.is_empty(),
        "{} replay mismatches",
        mismatches.len()
    );

    let mut output = SweepTiming::default();
    for call in calls.iter() {
        let timing = exclusive[call.id];
        output
            .raw
            .add(&call.entry, timing.raw.as_nanos().try_into()?);
        output
            .host
            .add(&call.entry, timing.host.as_nanos().try_into()?);
    }
    Ok(output)
}

fn read_trace(path: &Path) -> Result<Vec<Call>> {
    let mut calls: Vec<Call> = Vec::new();
    for line in BufReader::new(File::open(path)?).lines() {
        let call: Call = serde_json::from_str(&line?)
            .with_context(|| format!("trace line {}", calls.len() + 1))?;
        ensure!(
            call.schema == "wbb/vm-call/v1" && call.id == calls.len(),
            "invalid schema or call id {}",
            call.id
        );
        ensure!(
            call.parent.is_none_or(|parent| parent < call.id),
            "invalid parent for call {}",
            call.id
        );
        calls.push(call);
    }
    ensure!(!calls.is_empty(), "empty trace");
    let mut references = vec![0; calls.len()];
    for call in &calls {
        for child in call.queries.iter().filter_map(|query| query.child) {
            ensure!(
                calls
                    .get(child)
                    .is_some_and(|child| child.parent == Some(call.id)),
                "invalid child link {}/{child}",
                call.id
            );
            references[child] += 1;
        }
    }
    for call in &calls {
        ensure!(
            references[call.id] == usize::from(call.parent.is_some()),
            "unexpected child reference count for call {}",
            call.id
        );
    }
    Ok(calls)
}

fn run() -> Result<()> {
    let args: Vec<_> = std::env::args_os().skip(1).collect();
    ensure!(
        args.len() == 3 || (args.len() == 4 && args[3] == "--stream"),
        "usage: rust-replay TRACE.jsonl WASM_DIR CACHE_DIR [--stream]"
    );
    let calls = Rc::new(read_trace(Path::new(&args[0]))?);
    let cache = Rc::new(unsafe {
        // Cache contents include executable native code. Use a trusted, lane-owned cache.
        Cache::new(CacheOptions::new(
            PathBuf::from(&args[2]),
            "iterator,staking,stargate,cosmwasm_1_1,cosmwasm_1_2,cosmwasm_1_3,cosmwasm_1_4"
                .split(',').map(str::to_owned).collect::<std::collections::HashSet<_>>(),
            Size::mebi(100),
            Size::mebi(32),
        ))?
    });
    let mut modules = HashSet::new();
    for call in calls.iter() {
        if !modules.insert(call.checksum.clone()) {
            continue;
        }
        let path = Path::new(&args[1]).join(format!("{}.wasm", call.checksum));
        let wasm = fs::read(&path)
            .with_context(|| format!("reading {}", path.display()))?;
        let checksum = Checksum::generate(&wasm);
        ensure!(
            checksum.to_hex() == call.checksum,
            "checksum mismatch for {}",
            path.display()
        );
        if cache.load_wasm(&checksum).is_err() {
            cache.store_code(&wasm, true, true)?;
        }
    }

    if args.len() == 4 {
        println!("REPLAY_READY");
        io::stdout().flush()?;
        for line in io::stdin().lock().lines() {
            let mode = match line?.as_str() {
                "fair" => StorageMode::Fair,
                "bare" => StorageMode::Bare,
                other => bail!("unexpected storage mode {other}"),
            };
            let timing = time_sweep(cache.clone(), calls.clone(), mode)?;
            println!("{}", serde_json::to_string(&timing)?);
            io::stdout().flush()?;
        }
        return Ok(());
    }

    let fair = time_sweep(cache.clone(), calls.clone(), StorageMode::Fair);
    let bare = time_sweep(cache, calls.clone(), StorageMode::Bare);
    println!(
        "{}",
        serde_json::json!({
            "calls": calls.len(),
            "rust_fair": fair?,
            "rust_bare": bare?,
        })
    );
    Ok(())
}

fn main() {
    if let Err(error) = run() {
        eprintln!("{error:#}");
        std::process::exit(1);
    }
}
