use nibiru_bft_consensus::Step;

use super::*;
use crate::testing::{config, genesis, Home};

fn runtime() -> tokio::runtime::Runtime {
    tokio::runtime::Builder::new_multi_thread()
        .worker_threads(1)
        .enable_time()
        .build()
        .unwrap()
}

/// Runs the only validator of a chain, which decides alone, until it fails.
fn run_until_failure(home: &Home, state: State) -> (Stopped, Arc<RoundState>) {
    let runtime = runtime();
    let parts = home.parts(false, Box::new(|_, _| {}));
    let (driver, inbox) =
        Driver::new(config(Duration::from_millis(10)), state, parts).unwrap();
    let first = inbox.state.borrow().clone();
    (driver.run(runtime.handle()).unwrap_err(), first)
}

/// Before each signature the log has what led to it, and a block runs only
/// when it is saved and its height has ended in the log. After a failure the
/// node goes on from its files.
#[test]
fn logs_before_it_acts_and_restarts_from_its_files() {
    let home = Home::new();
    let state = genesis(&[&home], 1);
    *home.app.fail_extend_at.lock().unwrap() = 3;
    let (stopped, first) = run_until_failure(&home, state);
    assert!(
        matches!(stopped, Stopped::Failed("extend our vote", _)),
        "{stopped}"
    );
    assert_eq!((first.height, first.step), (1, Step::NewHeight));
    let calls = std::mem::take(&mut *home.app.calls.lock().unwrap());
    let of_height = |height| {
        [
            "sign Proposal after Timeout".to_string(),
            "sign Prevote after BlockPart".into(),
            "sign Precommit after Prevote".into(),
            format!("finalize after EndHeight {height}"),
        ]
    };
    assert_eq!(calls[..4], of_height(1));
    assert_eq!(calls[4..8], of_height(2));
    assert_eq!(calls[8..], of_height(3)[..2]);

    // The log brings the node back to its prevote without a timer.
    *home.app.fail_extend_at.lock().unwrap() = 5;
    let state = home.store.state().unwrap().unwrap();
    assert_eq!(state.last_block_height, 2);
    let (stopped, first) = run_until_failure(&home, state);
    assert!(
        matches!(stopped, Stopped::Failed("extend our vote", _)),
        "{stopped}"
    );
    assert_eq!((first.height, first.round), (3, 0));
    assert!(first.step >= Step::Precommit, "{:?}", first.step);
    assert_eq!(home.store.height().unwrap(), 4);
    let commit = home.store.extended_commit(4).unwrap().unwrap();
    assert_eq!(&commit.signatures[0].extension[..], b"extension");
}

/// A damaged end of the log is cut off, and the node still starts.
#[test]
fn repairs_a_damaged_log() {
    let home = Home::new();
    let state = genesis(&[&home], 1);
    *home.app.fail_extend_at.lock().unwrap() = 1;
    run_until_failure(&home, state.clone());
    let log = home.parts(false, Box::new(|_, _| {})).log;
    let mut bytes = std::fs::read(&log).unwrap();
    let end = bytes.len() - 1;
    bytes[end] ^= 1;
    std::fs::write(&log, bytes).unwrap();

    *home.app.fail_extend_at.lock().unwrap() = 2;
    let (stopped, _) = run_until_failure(&home, state);
    assert!(
        matches!(stopped, Stopped::Failed("extend our vote", _)),
        "{stopped}"
    );
    assert_eq!(home.store.height().unwrap(), 1);
}

/// Block sync brings the store to a height that the log has never seen. What
/// the node does after that must still be found by the next restart.
#[test]
fn a_log_from_before_block_sync_goes_on_at_the_new_height() {
    let home = Home::new();
    let state = genesis(&[&home], 1);
    *home.app.fail_extend_at.lock().unwrap() = 3;
    run_until_failure(&home, state);
    let state = home.store.state().unwrap().unwrap();
    let parts = home.parts(false, Box::new(|_, _| {}));
    let log = parts.log.clone();
    std::fs::remove_file(&log).unwrap();
    assert!(Wal::open(&log)
        .unwrap()
        .after_end_height(2)
        .unwrap()
        .is_none());
    drop(Driver::new(config(Duration::from_millis(10)), state, parts).unwrap());
    let mut after = Wal::open(&log)
        .unwrap()
        .after_end_height(2)
        .unwrap()
        .unwrap();
    assert!(after.next_entry().unwrap().is_none());
}

/// Without votes the height is never decided, but the node keeps running, and
/// ends when nobody can reach it.
#[test]
fn a_signer_that_refuses_does_not_stop_the_node() {
    let runtime = runtime();
    let home = Home::new();
    let state = genesis(&[&home], 0);
    let parts = home.parts(true, Box::new(|_, _| {}));
    let (driver, inbox) =
        Driver::new(config(Duration::ZERO), state, parts).unwrap();
    let Inbox {
        peers,
        control,
        mut state,
    } = inbox;
    let handle = runtime.handle().clone();
    let thread = std::thread::spawn(move || driver.run(&handle));
    runtime.block_on(async {
        let prevote = state.wait_for(|rs| rs.step >= Step::Prevote);
        tokio::time::timeout(Duration::from_secs(10), prevote)
            .await
            .unwrap()
            .unwrap();
    });
    drop((peers, control));
    thread.join().unwrap().unwrap();
    assert_eq!(home.store.height().unwrap(), 0);
}

#[derive(Default)]
struct Reports(std::sync::Mutex<Vec<(Vote, Vote)>>);

impl EvidencePool for Reports {
    fn pending(&self, _: i64) -> (Vec<Evidence>, i64) {
        (vec![], 0)
    }
    fn check(&self, _: &[Evidence]) -> Result<(), BoxError> {
        Ok(())
    }
    fn update(&self, _: &State, _: &[Evidence]) {}
    fn report_conflicting_votes(&self, first: Vote, second: Vote) {
        self.0.lock().unwrap().push((first, second));
    }
}

/// The machine reports a conflict each time a peer sends the vote.
#[test]
fn conflicting_votes_reach_the_evidence_pool_once() {
    let home = Home::new();
    let state = genesis(&[&home], 0);
    let reports = Arc::new(Reports::default());
    let parts = Parts {
        evidence: reports.clone(),
        ..home.parts(false, Box::new(|_, _| {}))
    };
    let (mut driver, _inbox) =
        Driver::new(config(Duration::ZERO), state, parts).unwrap();
    use VoteType::{Precommit, Prevote};
    let slots = [(0, Prevote), (0, Precommit), (1, Prevote)];
    for _ in 0..3 {
        for (round, kind) in slots {
            let pair = (
                Arc::new(vote(round, kind, 1)),
                Arc::new(vote(round, kind, 2)),
            );
            let action = Action::ReportConflictingVotes(pair.0, pair.1);
            driver.act(action).unwrap();
        }
    }
    let reports = reports.0.lock().unwrap();
    let heard: Vec<_> = reports
        .iter()
        .map(|(a, _)| (a.round, a.vote_type))
        .collect();
    assert_eq!(heard, slots);
}

fn vote(round: i32, vote_type: VoteType, block: u8) -> Vote {
    Vote {
        vote_type,
        height: 1,
        round,
        block_id: BlockId {
            hash: vec![block; 32].into(),
            parts: PartSetHeader {
                total: 1,
                hash: vec![block; 32].into(),
            },
        },
        timestamp: Time::ZERO,
        validator_address: vec![1; 20].into(),
        validator_index: 0,
        signature: vec![1; 64].into(),
        extension: Bytes::new(),
        extension_signature: Bytes::new(),
    }
}

/// The end of the last height is the record that says where to start reading.
#[test]
fn a_log_with_a_torn_end_of_height_is_repaired_before_it_goes_on() {
    let home = Home::new();
    let state = genesis(&[&home], 1);
    *home.app.fail_extend_at.lock().unwrap() = 3;
    run_until_failure(&home, state);
    let state = home.store.state().unwrap().unwrap();
    assert_eq!(state.last_block_height, 2);
    let start = || {
        let parts = home.parts(false, Box::new(|_, _| {}));
        let config = config(Duration::from_millis(10));
        Driver::new(config, state.clone(), parts).unwrap().0
    };
    let log = home.parts(false, Box::new(|_, _| {})).log;
    std::fs::remove_file(&log).unwrap();
    // Ends with the record of height 2, which then loses its last bytes.
    drop(start());
    let file = std::fs::File::options().write(true).open(&log).unwrap();
    file.set_len(file.metadata().unwrap().len() - 3).unwrap();
    let torn = std::fs::read(&log).unwrap();

    let mut driver = start();
    let saved = std::fs::read(log.with_file_name("wal.CORRUPTED")).unwrap();
    assert_eq!(saved, torn, "the damaged file is kept as it was");
    let mut ours = vote(0, VoteType::Prevote, 1);
    ours.height = 3;
    let input = Input::Vote {
        vote: ours.clone(),
        peer: None,
    };
    driver
        .log
        .write_sync(record::from_input(&input).unwrap())
        .unwrap();
    drop(driver);

    let mut driver = start();
    let logged = driver.read_log().unwrap().expect("the height is there");
    assert!(
        logged.iter().any(
            |input| matches!(input, Input::Vote { vote, .. } if *vote == ours)
        ),
        "{logged:?}"
    );
}

/// A full disk stops the node. A message that is too large for the log does
/// not, because any peer can send one.
#[test]
fn a_failed_write_to_the_log_stops_the_node() {
    let home = Home::new();
    let state = genesis(&[&home], 0);
    let parts = home.parts(false, Box::new(|_, _| {}));
    let log = parts.log.clone();
    let (mut driver, _inbox) =
        Driver::new(config(Duration::ZERO), state, parts).unwrap();
    let from_peer = |size| {
        let mut vote = vote(0, VoteType::Precommit, 1);
        vote.extension = vec![1; size].into();
        Input::Vote {
            vote,
            peer: Some("peer".into()),
        }
    };
    driver.handle(from_peer(2 << 20)).unwrap();

    // Every write to this device fails as on a full disk. The older file keeps
    // the log from starting anew.
    let full = log.with_file_name("full");
    std::fs::write(log.with_file_name("full.000"), []).unwrap();
    std::os::unix::fs::symlink("/dev/full", &full).unwrap();
    driver.log = Wal::open(&full).unwrap();
    let stopped = driver.handle(from_peer(100_000)).unwrap_err();
    assert!(
        matches!(
            stopped,
            Stopped::Failed("write a peer's message to the log", _)
        ),
        "{stopped}"
    );
}
