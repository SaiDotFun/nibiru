use std::any::Any;
use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::fmt;
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::path::Path;

use anyhow::{ensure, Result};
use nibiru_node_abci::abci::{RequestCommit, RequestFinalizeBlock, ResponseFinalizeBlock};
use nibiru_node_abci::Application;
use nibiru_node_commitment::{app_hash, Change, Summary};
use nibiru_node_store::{split_store_key, store_key};
use nibiru_node_types::KvRead;

use crate::compare::{
    Comparison, Difference, Phase, GAS_WITHOUT_METER, GAS_WITHOUT_METER_THEN_CONTRACT,
    EPOCHS, IBC_LOCALHOST_CLIENT,
};
use crate::trace::{Phases, Records, Start, Trace};

/// An application under test.
pub trait Node {
    /// Drops what it had and starts on `records`, as if it had committed them
    /// at `height`. Height 0 without records is a chain before genesis.
    /// `wasm` holds the contract code, in files named `CHECKSUM.wasm`.
    fn start(&mut self, stores: &[String], height: u64, records: &Records, wasm: &Path)
        -> Result<()>;
    fn app(&self) -> &dyn Application;
    /// Every committed record. See [`read_all`].
    fn records(&self) -> Result<Records>;
}

pub fn read_all(state: &dyn KvRead) -> Result<Records> {
    Ok(state.range(None, None, false)?.collect::<nibiru_node_types::Result<_>>()?)
}

#[derive(Default)]
pub struct Options<'a> {
    /// The first block to run. By default the node runs genesis too, if the
    /// trace has it. Otherwise it starts on Go's records.
    pub from: Option<u64>,
    /// After a block that differs, start again on Go's records instead of
    /// stopping. Each block is then tested alone.
    pub keep_going: bool,
    /// With `keep_going`: go on from the node's own state after a difference.
    /// Only a failure starts it on Go's records again. A wrong record is then
    /// reported in every block until it is right.
    pub own_state: bool,
    /// Kinds of difference ([`Difference::what`]) that are intended. The report
    /// lists their heights by name, and they do not stop a run.
    pub intended: &'a [&'a str],
}

#[derive(Debug, Default, PartialEq, Eq)]
pub struct Report {
    /// Blocks run, and those of them without an unintended difference.
    pub blocks: u64,
    pub equal: u64,
    pub txs: u64,
    /// The heights at which each kind of thing differed, once per difference.
    pub different: BTreeMap<String, Vec<u64>>,
    pub intended: BTreeMap<String, Vec<u64>>,
    /// One entry for each block run.
    pub phases: Vec<BlockPhases>,
}

/// Which phases of a block had an unintended difference, to show progress
/// before whole blocks are equal. The responses and the records that Go wrote
/// count for their phase. Go's last writer of a record decides, so an early
/// phase can look equal although a later one hides its difference.
#[derive(Debug, PartialEq, Eq)]
pub struct BlockPhases {
    pub height: u64,
    pub txs: usize,
    /// Holds [`Phase::Unknown`] if only the application under test wrote a
    /// record, or if it failed.
    pub different: BTreeSet<Phase>,
    /// The application failed, so nothing was compared.
    pub failed: bool,
}

impl BlockPhases {
    pub fn equal(&self) -> Vec<Phase> {
        if self.failed {
            return vec![];
        }
        let txs = (0..self.txs).map(Phase::Tx);
        let all = std::iter::once(Phase::Begin).chain(txs).chain([Phase::End]);
        all.filter(|p| !self.different.contains(p)).collect()
    }
}

impl fmt::Display for BlockPhases {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let list = |phases: Vec<Phase>| match phases.is_empty() {
            true => "none".to_string(),
            false => phases.iter().map(Phase::to_string).collect::<Vec<_>>().join(", "),
        };
        let different = list(self.different.iter().copied().collect());
        write!(f, "height {}: equal: {}; different: {different}", self.height, list(self.equal()))
    }
}

/// Runs the trace on `node` and passes each unintended difference to `found`, in
/// the order of execution. It stops after the first block that has one, unless
/// [`Options::keep_going`] is set.
pub fn replay(
    mut trace: Trace,
    node: &mut dyn Node,
    options: &Options,
    mut found: impl FnMut(&Difference),
) -> Result<Report> {
    let mut report = Report::default();
    let mut go = GoState::new(&trace.stores);
    // The phase in which Go last wrote each record since the last comparison.
    let mut writers = HashMap::new();
    let wasm = trace.wasm_dir();
    // Whether the node holds the state before the next block.
    let mut ready = false;
    // Genesis is committed with the first block, so no node can start between.
    let mut uncommitted = None;

    match std::mem::replace(&mut trace.start, Start::State(0, Records::new())) {
        Start::State(height, records) => {
            ensure!(options.from.map_or(true, |from| from > height), "the trace starts later");
            go.load(records);
        }
        Start::Genesis(genesis) => {
            let first = genesis.request.initial_height.max(1) as u64;
            uncommitted = Some(first);
            for write in genesis.writes.values().flatten() {
                writers.insert(write.state_key.clone(), Phase::Genesis);
            }
            go.apply(&genesis.writes);
            if options.from.map_or(true, |from| from <= first) {
                node.start(&trace.stores, 0, &Records::new(), &wasm)?;
                let mut c = Comparison { height: first - 1, found: vec![] };
                let result = guard(|| node.app().init_chain(genesis.request.clone()));
                match result {
                    Ok(rust) => {
                        let go = &genesis.response;
                        let at = Phase::Genesis;
                        c.value(at, "validator updates", &go.validators, &rust.validators);
                        c.value(
                            at,
                            "consensus param updates",
                            &go.consensus_params,
                            &rust.consensus_params,
                        );
                        ready = true;
                    }
                    Err(e) => c.add(Phase::Genesis, "failure", String::new(), "none".into(), e),
                }
                let clean = settle(c, options, &mut report, &mut found);
                if !clean && !options.keep_going {
                    return Ok(report);
                }
            }
        }
    }

    while let Some(mut block) = trace.next_block()? {
        let height = block.request.height as u64;
        let txs = block.request.txs.len();
        for (&number, writes) in &block.writes {
            for write in writes {
                writers.insert(write.state_key.clone(), Phase::of(number, txs));
            }
        }
        if !ready && (options.from.is_some_and(|from| height < from) || uncommitted == Some(height)) {
            go.apply(&block.writes);
            writers.clear();
            continue;
        }
        if !ready {
            node.start(&trace.stores, height - 1, &go.records, &wasm)?;
        }
        let mut c = Comparison { height, found: vec![] };
        let mut writes = block.writes;
        if options.intended.contains(&IBC_LOCALHOST_CLIENT) {
            let client = store_key("ibc", b"clients/09-localhost/clientState");
            withhold(&mut writes, &mut c, IBC_LOCALHOST_CLIENT, |key| key == client);
        }
        if options.intended.contains(&EPOCHS) {
            let epoch = store_key("epochs", &[1]);
            withhold(&mut writes, &mut c, EPOCHS, |key| key.starts_with(&epoch));
            for event in block.response.events.extract_if(.., |e| {
                ["nibiru.epochs.v1.EventEpochEnd", "nibiru.epochs.v1.EventEpochStart"]
                    .contains(&&e.r#type[..])
            }) {
                c.add(Phase::Begin, EPOCHS, event.r#type, "present".into(), "absent".into());
            }
        }
        go.apply(&writes);
        ensure!(
            !options.intended.contains(&EPOCHS)
                || !go.records.contains_key(&store_key("wasm", b"\x11x/epochs")),
            "height {height}: x/epochs is a contract, so {EPOCHS:?} cannot be intended",
        );

        let sent = block.request.txs.clone();
        let mut failed = false;
        match execute(node.app(), block.request) {
            Ok(rust) => {
                c.responses(&sent, &block.response, &rust);
                let before = c.found.len();
                c.records(&go.records, &node.records()?, &writers);
                ready = c.found.len() == before;
                if ready {
                    let want = go.app_hash();
                    c.bytes(Phase::End, "app hash", String::new(), Some(&want), Some(&rust.app_hash));
                }
                // The block's gas differs too, so later state may.
                ready &= !c.found.iter().any(|d| {
                    [GAS_WITHOUT_METER, GAS_WITHOUT_METER_THEN_CONTRACT].contains(&&d.what[..])
                });
            }
            Err(e) => {
                c.add(Phase::Unknown, "failure", String::new(), "none".into(), e);
                ready = false;
                failed = true;
            }
        }
        ready |= options.own_state && !failed;
        writers.clear();
        report.blocks += 1;
        report.txs += txs as u64;
        let unintended = c.found.iter().filter(|d| !options.intended.contains(&&d.what[..]));
        report.phases.push(BlockPhases {
            height,
            txs,
            different: unintended.map(|d| d.phase).collect(),
            failed,
        });
        if settle(c, options, &mut report, &mut found) {
            report.equal += 1;
        } else if !options.keep_going {
            break;
        }
    }
    Ok(report)
}

/// Takes Go's writes of these records at the start of a block out of it, and
/// adds each as a difference. The state that Go's records are compared in then
/// keeps the old value, so a node that writes such a record still differs.
fn withhold(writes: &mut Phases, c: &mut Comparison, what: &str, of: impl Fn(&[u8]) -> bool) {
    let Some(begin) = writes.get_mut(&0) else { return };
    for write in begin.extract_if(.., |w| of(&w.state_key) && w.value.is_some()) {
        c.bytes(Phase::Begin, what, String::new(), write.value.as_deref(), None);
    }
}

/// Counts and passes on what a comparison found. Returns whether all of it
/// was intended.
fn settle(
    mut c: Comparison,
    options: &Options,
    report: &mut Report,
    found: &mut impl FnMut(&Difference),
) -> bool {
    c.found.sort_by_key(|d| d.phase);
    let mut clean = true;
    for d in &c.found {
        let counts = if options.intended.contains(&&d.what[..]) {
            &mut report.intended
        } else {
            clean = false;
            found(d);
            &mut report.different
        };
        counts.entry(d.what.clone()).or_default().push(d.height);
    }
    clean
}

fn execute(
    app: &dyn Application,
    request: RequestFinalizeBlock,
) -> Result<ResponseFinalizeBlock, String> {
    guard(|| {
        let response = app.finalize_block(request)?;
        app.commit(RequestCommit {})?;
        Ok(response)
    })
}

/// Turns an error or a panic into text. The caller starts the node again.
fn guard<T>(run: impl FnOnce() -> nibiru_node_types::Result<T>) -> Result<T, String> {
    match catch_unwind(AssertUnwindSafe(run)) {
        Ok(result) => result.map_err(|e| format!("error: {e}")),
        Err(panic) => Err(format!("panic: {}", panic_text(&*panic))),
    }
}

fn panic_text(panic: &(dyn Any + Send)) -> &str {
    let text = panic.downcast_ref::<String>().map(|s| &s[..]);
    text.or_else(|| panic.downcast_ref::<&str>().copied()).unwrap_or("without a message")
}

/// What the Go node holds, and the app hash it would have on the flat store.
struct GoState {
    records: Records,
    summaries: BTreeMap<String, Summary>,
}

impl GoState {
    fn new(stores: &[String]) -> Self {
        let summaries = stores.iter().map(|s| (s.clone(), Summary::default())).collect();
        Self { records: Records::new(), summaries }
    }

    fn load(&mut self, records: Records) {
        for (state_key, value) in &records {
            self.change(state_key, None, Some(value.clone()));
        }
        self.records = records;
    }

    fn apply(&mut self, writes: &Phases) {
        for write in writes.values().flatten() {
            let old = match &write.value {
                Some(value) => self.records.insert(write.state_key.clone(), value.clone()),
                None => self.records.remove(&write.state_key),
            };
            self.change(&write.state_key, old, write.value.clone());
        }
    }

    fn change(&mut self, state_key: &[u8], old: Option<Vec<u8>>, new: Option<Vec<u8>>) {
        let (store, key) = split_store_key(state_key).expect("the trace reader built this key");
        let change = Change { key: key.to_vec(), old, new };
        self.summaries.entry(store.clone()).or_default().apply(&store, &[change]);
    }

    fn app_hash(&self) -> [u8; 32] {
        app_hash(&self.summaries.iter().map(|(s, sum)| (s.clone(), sum.checksum())).collect())
    }
}
