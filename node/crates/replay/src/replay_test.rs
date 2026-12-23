//! The application under test plays back the trace itself, on a real
//! `FlatStore`, with one fault. The trace comes from a Go localnet (see
//! `testdata/README.md`).

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::Mutex;

use anyhow::Result;
use nibiru_node_abci::{abci::*, Application};
use nibiru_node_store::{store_key, FlatStore};
use nibiru_node_types::{self as types, Batch, StateStore};
use prost::bytes::Bytes;
use tempfile::TempDir;

use crate::compare::Comparison;
use crate::*;

type Fault = Box<
    dyn Fn(u64, &mut ResponseFinalizeBlock, &mut Batch) -> types::Result<()> + Send + Sync,
>;

struct Player {
    genesis: Option<Genesis>,
    blocks: HashMap<i64, Block>,
    fault: Fault,
    store: FlatStore,
    /// Genesis writes, until the first block commits them.
    pending: Mutex<Batch>,
}

fn batch(phases: &Phases) -> Batch {
    phases.values().flatten().map(|w| (w.state_key.clone(), w.value.clone())).collect()
}

impl Application for Player {
    fn init_chain(&self, _: RequestInitChain) -> types::Result<ResponseInitChain> {
        let genesis = self.genesis.as_ref().unwrap();
        *self.pending.lock().unwrap() = batch(&genesis.writes);
        Ok(genesis.response.clone())
    }

    fn finalize_block(&self, r: RequestFinalizeBlock) -> types::Result<ResponseFinalizeBlock> {
        let block = &self.blocks[&r.height];
        assert_eq!(r, block.request);
        let mut writes = std::mem::take(&mut *self.pending.lock().unwrap());
        writes.extend(batch(&block.writes));
        let mut response = block.response.clone();
        response.app_hash = Bytes::new();
        (self.fault)(r.height as u64, &mut response, &mut writes)?;
        let hash = self.store.commit(r.height as u64, writes)?;
        if response.app_hash.is_empty() {
            response.app_hash = Bytes::copy_from_slice(&hash);
        }
        Ok(response)
    }

    fn commit(&self, _: RequestCommit) -> types::Result<ResponseCommit> {
        Ok(Default::default())
    }
    fn info(&self, _: RequestInfo) -> types::Result<ResponseInfo> {
        unreachable!()
    }
    fn query(&self, _: RequestQuery) -> types::Result<ResponseQuery> {
        unreachable!()
    }
    fn check_tx(&self, _: RequestCheckTx) -> types::Result<ResponseCheckTx> {
        unreachable!()
    }
}

struct PlayerNode {
    fault: Option<Fault>,
    app: Option<Player>,
    dir: TempDir,
    starts: Vec<u64>,
}

impl Node for PlayerNode {
    fn start(&mut self, stores: &[String], height: u64, records: &Records, _: &Path) -> Result<()> {
        let fault = self.app.take().map(|p| p.fault).or(self.fault.take()).unwrap();
        let path = self.dir.path().join(format!("{}", self.starts.len()));
        self.starts.push(height);
        let stores: Vec<&str> = stores.iter().map(|s| &s[..]).collect();
        let store = FlatStore::open(path, &stores)?;
        if height > 0 {
            store.commit(height, records.iter().map(|(k, v)| (k.clone(), Some(v.clone()))).collect())?;
        }
        let (genesis, blocks) = read(&fixture());
        self.app = Some(Player { genesis, blocks, fault, store, pending: Default::default() });
        Ok(())
    }
    fn app(&self) -> &dyn Application {
        self.app.as_ref().unwrap()
    }
    fn records(&self) -> Result<Records> {
        read_all(&self.app.as_ref().unwrap().store.latest()?)
    }
}

fn fixture() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR")).join("testdata/trace")
}

fn read(dir: &Path) -> (Option<Genesis>, HashMap<i64, Block>) {
    let mut trace = Trace::open(dir).unwrap();
    let mut blocks = HashMap::new();
    while let Some(block) = trace.next_block().unwrap() {
        blocks.insert(block.request.height, block);
    }
    let genesis = match trace.start {
        Start::Genesis(genesis) => Some(*genesis),
        Start::State(..) => None,
    };
    (genesis, blocks)
}

/// The first height whose transaction at `tx` in the block passes `test`.
fn find(test: impl Fn(&ExecTxResult) -> bool) -> (u64, usize) {
    let (_, blocks) = read(&fixture());
    let mut found: Vec<(u64, usize)> = blocks
        .values()
        .flat_map(|b| {
            let results = b.response.tx_results.iter().enumerate();
            results.filter(|(_, r)| test(r)).map(|(i, _)| (b.request.height as u64, i))
        })
        .collect();
    found.sort();
    found[0]
}

fn run(
    options: &Options,
    fault: impl Fn(u64, &mut ResponseFinalizeBlock, &mut Batch) -> types::Result<()>
        + Send
        + Sync
        + 'static,
) -> (Report, Vec<Difference>, Vec<u64>) {
    let mut node = PlayerNode {
        fault: Some(Box::new(fault)),
        app: None,
        dir: tempfile::tempdir().unwrap(),
        starts: vec![],
    };
    let mut found = vec![];
    let trace = Trace::open(fixture()).unwrap();
    let report = replay(trace, &mut node, options, |d| found.push(d.clone())).unwrap();
    (report, found, node.starts)
}

#[test]
fn the_same_execution_has_no_difference() {
    let last = read(&fixture()).1.len() as u64;
    let (report, found, starts) = run(&Options::default(), |_, _, _| Ok(()));
    assert_eq!(found, []);
    // `equal` includes the app hash that FlatStore computed on its own.
    assert_eq!((report.blocks, report.equal), (last, last));
    assert_eq!(starts, [0]);

    let from = Options { from: Some(9), ..Default::default() };
    let (report, found, starts) = run(&from, |_, _, _| Ok(()));
    assert_eq!(found, []);
    assert_eq!((report.blocks, starts), (last - 8, vec![8]));
}

#[test]
fn each_kind_of_fault_is_found_where_it_happened() {
    let (at, tx) = find(|r| r.code == 0 && r.gas_wanted > 0);
    let (_, blocks) = read(&fixture());
    let block = &blocks[&(at as i64)];
    let write = block.writes[&(tx as u32 + 1)].last().unwrap().clone();
    assert!(write.value.is_some());
    let written = write.state_key.clone();
    let (store, _) = nibiru_node_store::split_store_key(&written).unwrap();
    let store = format!("store {store}");
    let in_tx = Phase::Tx(tx);

    type Plant = Box<dyn Fn(&mut ResponseFinalizeBlock, &mut Batch) -> types::Result<()> + Send + Sync>;
    let (a, b) = (written.clone(), written.clone());
    let cases: Vec<(&str, Phase, Plant)> = vec![
        ("code", in_tx, Box::new(move |r, _| Ok(r.tx_results[tx].code = 7))),
        ("gas used", in_tx, Box::new(move |r, _| Ok(r.tx_results[tx].gas_used += 1))),
        // Zero gas is only accepted where Go had no meter.
        ("gas used", in_tx, Box::new(move |r, _| Ok(r.tx_results[tx].gas_used = 0))),
        ("gas wanted", in_tx, Box::new(move |r, _| Ok(r.tx_results[tx].gas_wanted += 1))),
        ("data", in_tx, Box::new(move |r, _| Ok(r.tx_results[tx].data = vec![1].into()))),
        ("log", in_tx, Box::new(move |r, _| Ok(r.tx_results[tx].log.push('x')))),
        ("event", in_tx, Box::new(move |r, _| {
            r.tx_results[tx].events[1].attributes[0].value.push('x');
            Ok(())
        })),
        ("event", Phase::Begin, Box::new(|r, _| Ok(drop(r.events.remove(0))))),
        ("tx result count", Phase::End, Box::new(|r, _| Ok(drop(r.tx_results.pop())))),
        ("validator updates", Phase::End, Box::new(|r, _| {
            Ok(r.validator_updates.push(Default::default()))
        })),
        ("app hash", Phase::End, Box::new(|r, _| Ok(r.app_hash = vec![1; 32].into()))),
        (&store, in_tx, Box::new(move |_, w| {
            Ok(w.get_mut(&a).unwrap().as_mut().unwrap().push(1))
        })),
        (&store, in_tx, Box::new(move |_, w| Ok(drop(w.insert(b.clone(), None))))),
        ("store bank", Phase::Unknown, Box::new(|_, w| {
            Ok(drop(w.insert(store_key("bank", b"\xff\xff"), Some(vec![1]))))
        })),
        ("failure", Phase::Unknown, Box::new(|_, _| Err(types::Error::Invalid("planted".into())))),
        ("failure", Phase::Unknown, Box::new(|_, _| panic!("planted"))),
    ];
    for (what, phase, plant) in cases {
        let options = Options { intended: &[GAS_WITHOUT_METER], ..Default::default() };
        let (report, found, _) =
            run(&options, move |h, r, w| if h == at { plant(r, w) } else { Ok(()) });
        let first = found.iter().map(|d| (d.height, d.phase, &d.what[..])).next();
        assert_eq!(first, Some((at, phase, what)), "{found:?}");
        assert_eq!(found.len(), 1, "{found:?}");
        assert_eq!(report.equal, report.blocks - 1, "{what}");
        let block = report.phases.last().unwrap();
        assert_eq!(block.different, [phase].into(), "{what}");
        let equal = match what {
            "failure" => 0,
            _ => block.txs + 2 - usize::from(phase != Phase::Unknown),
        };
        assert_eq!(block.equal().len(), equal, "{what}: {block}");
    }
}

#[test]
fn keep_going_restarts_from_the_state_of_go() {
    let (_, blocks) = read(&fixture());
    let last = blocks.len() as u64;
    let options = Options { keep_going: true, ..Default::default() };
    let (report, found, starts) = run(&options, |height, _, writes| {
        if height == 5 {
            writes.insert(store_key("bank", b"x"), Some(vec![1]));
        }
        assert!(height != 7, "planted");
        Ok(())
    });
    assert_eq!(starts, [0, 5, 7]);
    assert_eq!((report.blocks, report.equal), (last, last - 2));
    assert_eq!(report.different["store bank"], [5]);
    assert_eq!(report.different["failure"], [7]);
    assert_eq!(found[1].rust, "panic: planted");
    assert_eq!(report.phases.len() as u64, last);
    let shown = |height: usize| report.phases[height - 1].to_string();
    assert_eq!(shown(6), "height 6: equal: begin block, end block; different: none");
    assert_eq!(shown(7), "height 7: equal: none; different: unknown phase");
}

#[test]
fn native_epochs_cannot_be_intended_with_the_contract() {
    let run = |with_contract| {
        let mut trace = Trace::open(fixture().with_file_name("late")).unwrap();
        let Start::State(_, records) = &mut trace.start else { panic!("no state") };
        if with_contract {
            records.insert(store_key("wasm", b"\x11x/epochs"), vec![1; 32]);
        }
        let mut node = PlayerNode {
            fault: Some(Box::new(|_, _, _| Ok(()))),
            app: None,
            dir: tempfile::tempdir().unwrap(),
            starts: vec![],
        };
        let options = Options { intended: &[EPOCHS], ..Default::default() };
        replay(trace, &mut node, &options, |_| ())
    };
    assert!(run(false).is_ok());
    let error = run(true).unwrap_err().to_string();
    assert!(error.contains("x/epochs is a contract"), "{error}");
}

#[test]
fn own_state_keeps_a_wrong_record() {
    let last = read(&fixture()).1.len() as u64;
    let options = Options { keep_going: true, own_state: true, ..Default::default() };
    let (report, _, starts) = run(&options, |height, _, writes| {
        if height == 5 {
            writes.insert(store_key("bank", b"x"), Some(vec![1]));
        }
        assert!(height != 7, "planted");
        Ok(())
    });
    assert_eq!(starts, [0, 7]);
    assert_eq!(report.different["store bank"], [5, 6]);
    assert_eq!((report.blocks, report.equal), (last, last - 3));
}

/// A transaction with this gas limit in its fee.
fn tx(gas_limit: u8) -> Bytes {
    // TxRaw { auth_info_bytes: AuthInfo { fee: Fee { gas_limit } } }
    vec![0x12, 4, 0x12, 2, 0x10, gas_limit].into()
}

#[test]
fn zero_gas_is_a_case_of_its_own_only_without_a_meter() {
    let refused = |code, gas_used| ExecTxResult {
        codespace: "sdk".into(),
        code,
        gas_used,
        ..Default::default()
    };
    let what = |tx: &Bytes, go: ExecTxResult, rust: ExecTxResult, next: ExecTxResult| {
        let of = |r| ResponseFinalizeBlock {
            tx_results: vec![r, next.clone()],
            ..Default::default()
        };
        let mut c = Comparison { height: 3, found: vec![] };
        c.responses(&[tx.clone(), Bytes::new()], &of(go), &of(rust));
        c.found.into_iter().map(|d| d.what).collect::<Vec<_>>()
    };
    let none = ExecTxResult::default;
    let undecodable = Bytes::from_static(b"\xff");
    for tx in [&undecodable, &tx(9)] {
        assert_eq!(what(tx, refused(2, 50), refused(2, 0), none()), [GAS_WITHOUT_METER]);
        assert_eq!(what(tx, refused(2, 50), refused(2, 1), none()), ["gas used"]);
        assert_eq!(what(tx, refused(2, 50), refused(3, 0), none()), ["code", "gas used"]);
    }
    // It asked for no gas, and had a meter.
    assert_eq!(what(&tx(0), refused(11, 50), refused(11, 0), none()), ["gas used"]);
    let metered = ExecTxResult { gas_wanted: 9, ..refused(5, 50) };
    let zero = ExecTxResult { gas_used: 0, ..metered.clone() };
    assert_eq!(what(&tx(9), metered, zero, none()), ["gas used"]);

    let creates = ExecTxResult {
        events: vec![Event { r#type: "instantiate".into(), attributes: vec![] }],
        ..Default::default()
    };
    assert_eq!(
        what(&undecodable, refused(2, 50), refused(2, 0), creates),
        [GAS_WITHOUT_METER_THEN_CONTRACT]
    );
}

#[test]
fn a_trace_that_was_cut_off_is_an_error() {
    let dir = tempfile::tempdir().unwrap();
    let bytes = std::fs::read(fixture().join("trace.bin")).unwrap();
    // Without the last frame, and inside a frame.
    for len in [bytes.len() - 13, bytes.len() - 20] {
        std::fs::write(dir.path().join("trace.bin"), &bytes[..len]).unwrap();
        let mut trace = Trace::open(dir.path()).unwrap();
        let error = loop {
            match trace.next_block() {
                Ok(block) => assert!(block.is_some(), "the end was not missed"),
                Err(error) => break format!("{error:#}"),
            }
        };
        assert!(error.contains("cut off"), "{error}");
    }
}

#[test]
fn a_state_export_is_the_state_that_the_blocks_reached() {
    let (genesis, blocks) = read(&fixture());
    let late = Trace::open(fixture().with_file_name("late")).unwrap();
    let Start::State(height, records) = late.start else { panic!("no state") };
    let mut want = batch(&genesis.unwrap().writes);
    for h in 1..=height as i64 {
        want.extend(batch(&blocks[&h].writes));
    }
    let want: Records = want.into_iter().filter_map(|(k, v)| Some((k, v?))).collect();
    assert_eq!(records, want);
}

#[test]
fn only_the_ibc_client_write_of_go_is_intended() {
    let client = store_key("ibc", b"clients/09-localhost/clientState");
    let other = store_key("ibc", b"clients/09-localhost/other");
    let last = read(&fixture()).1.len() as u64;
    let on = Options { intended: &[IBC_LOCALHOST_CLIENT], ..Default::default() };
    // The genesis write arrives with the first block.
    let (key, genesis) = (client.clone(), batch(&read(&fixture()).0.unwrap().writes));
    let start = genesis[&client].clone();
    let without_ibc = move |height: u64, w: &mut Batch| {
        w.remove(&key);
        if height == 1 {
            w.insert(key.clone(), start.clone());
        }
    };

    let (plain, rest) = (without_ibc.clone(), without_ibc.clone());
    let (report, found, starts) = run(&on, move |h, _, w| Ok(plain(h, w)));
    assert_eq!(found, []);
    assert_eq!((report.equal, starts), (last, vec![0]));
    assert_eq!(report.intended[IBC_LOCALHOST_CLIENT], (1..=last).collect::<Vec<_>>());
    let (_, found, _) = run(&Options::default(), move |h, _, w| Ok(rest(h, w)));
    assert_eq!(found[0].what, "store ibc");

    // Another record, a write of this record, and its deletion still count.
    for (key, value) in [(other, Some(vec![1])), (client.clone(), Some(vec![1])), (client, None)] {
        let plain = without_ibc.clone();
        let (_, found, _) = run(&on, move |h, _, w| {
            plain(h, w);
            if h == 5 {
                w.insert(key.clone(), value.clone());
            }
            Ok(())
        });
        let found: Vec<_> = found.iter().map(|d| (d.height, &d.what[..])).collect();
        assert_eq!(found, [(5, "store ibc")]);
    }
}

#[test]
fn an_out_of_gas_log_may_lack_only_the_location() {
    let what = |rust: &str| {
        let of = |log: &str| ResponseFinalizeBlock {
            tx_results: vec![ExecTxResult { log: log.into(), ..Default::default() }],
            ..Default::default()
        };
        let go = "out of gas in location: ReadFlat; gasWanted: 5, gasUsed: 6: out of gas";
        let mut c = Comparison { height: 3, found: vec![] };
        c.responses(&[Bytes::new()], &of(go), &of(rust));
        c.found.into_iter().map(|d| d.what).collect::<Vec<_>>()
    };
    assert_eq!(what("out of gas; gasWanted: 5, gasUsed: 6: out of gas"), [OUT_OF_GAS_LOCATION]);
    assert_eq!(what("out of gas; gasWanted: 5, gasUsed: 7: out of gas"), ["log"]);
}

#[test]
fn only_what_go_does_for_epochs_is_intended() {
    // Epochs start in the first block, so its genesis records stay.
    let epoch = store_key("epochs", &[1]);
    let genesis = batch(&read(&fixture()).0.unwrap().writes);
    let on = Options { intended: &[EPOCHS], ..Default::default() };
    let without = move |h: u64, r: &mut ResponseFinalizeBlock, w: &mut Batch| {
        if h == 1 {
            r.events.retain(|e| !e.r#type.starts_with("nibiru.epochs.v1."));
            w.retain(|key, _| !key.starts_with(&epoch));
            w.extend(genesis.iter().filter(|(k, _)| k.starts_with(&epoch)).map(|(k, v)| (k.clone(), v.clone())));
        }
    };
    let plain = without.clone();
    let (report, found, _) = run(&on, move |h, r, w| Ok(plain(h, r, w)));
    assert_eq!(found, []);
    // Four records and four events.
    assert_eq!(report.intended[EPOCHS], [1; 8]);

    let (_, found, _) = run(&on, move |h, r, w| {
        without(h, r, w);
        if h == 1 {
            w.insert(store_key("epochs", &[2]), Some(vec![1]));
        }
        Ok(())
    });
    let found: Vec<_> = found.iter().map(|d| (d.height, &d.what[..])).collect();
    assert_eq!(found, [(1, "store epochs")]);
}
