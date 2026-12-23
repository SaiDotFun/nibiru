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

/// Does what `run` does with the driver's own messages and its timer.
fn send_own(driver: &mut Driver) {
    while let Some(input) = driver.own.pop_front() {
        driver.handle(input).unwrap();
    }
}

fn fire(driver: &mut Driver) {
    let (_, timeout) = driver.timer.take().expect("a timer");
    driver.handle(Input::Timeout(timeout)).unwrap();
    send_own(driver);
}

/// Four validators. The test runs the driver of the first one.
struct Four {
    /// The last one proposes in round 0.
    homes: Vec<Home>,
    state: State,
}

fn address(home: &Home) -> Vec<u8> {
    home.signer().public_key().unwrap().address().to_vec()
}

fn start(home: &Home, state: &State) -> Driver {
    start_with(home, state, config(Duration::ZERO))
}

fn start_with(home: &Home, state: &State, config: Config) -> Driver {
    let parts = home.parts(false, Box::new(|_, _| {}));
    let (mut driver, _) = Driver::new(config, state.clone(), parts).unwrap();
    driver.handle(Input::Start).unwrap();
    driver
}

fn lock(driver: &Driver) -> (i32, Option<BlockId>) {
    let rs = driver.machine.round_state();
    (
        rs.locked_round,
        rs.locked_block.as_ref().map(|b| b.id.clone()),
    )
}

impl Four {
    fn new() -> Self {
        Self::with((0..4).map(|_| Home::new()).collect())
    }

    fn with(mut homes: Vec<Home>) -> Self {
        let state = genesis(&homes.iter().collect::<Vec<_>>(), 0);
        let first = state.validators.proposer().unwrap().address.clone();
        homes.sort_by_key(|home| address(home)[..] == first[..]);
        Self { homes, state }
    }

    fn index(&self, by: usize) -> usize {
        let address = address(&self.homes[by]);
        self.state.validators.get_by_address(&address).unwrap().0
    }

    fn vote(
        &self,
        by: usize,
        kind: VoteType,
        round: i32,
        block_id: &BlockId,
    ) -> Input {
        let mut vote = vote(round, kind, 9);
        vote.block_id = block_id.clone();
        vote.timestamp = Time::from_unix_nanos(1_700_000_001_000_000_000);
        vote.validator_address = address(&self.homes[by]).into();
        vote.validator_index = self.index(by) as i32;
        self.homes[by].sign_anything(&self.state.chain_id, &mut vote);
        // As in `sign_vote` of the driver: extensions are off here.
        vote.extension_signature.clear();
        let peer = Some("peer".into());
        Input::Vote { vote, peer }
    }

    /// The proposal for round 0, its parts, and the ID of its block.
    fn proposal(&self) -> (Input, Vec<Input>, BlockId) {
        let mut driver = start(&self.homes[3], &self.state);
        let (_, timeout) = driver.timer.take().unwrap();
        driver.handle(Input::Timeout(timeout)).unwrap();
        let (mut proposed, mut parts) = (None, vec![]);
        for mut input in std::mem::take(&mut driver.own) {
            match &mut input {
                Input::Proposal { proposal, peer } => {
                    *peer = Some("peer".into());
                    let id = proposal.block_id.clone();
                    proposed = Some((input, id));
                }
                Input::BlockPart { peer, .. } => {
                    *peer = Some("peer".into());
                    parts.push(input);
                }
                _ => {}
            }
        }
        let (proposal, id) = proposed.expect("a proposal");
        (proposal, parts, id)
    }
}

/// One validator votes twice. Its second vote is refused, and counts when it
/// comes again after a peer's claim. The block arrives after our own prevote.
#[test]
fn a_restart_keeps_the_lock() {
    use VoteType::Prevote;
    let net = Four::new();
    let me = net.index(0);
    let (proposal, parts, block) = net.proposal();
    let other = vote(0, Prevote, 9).block_id;

    let mut driver = start(&net.homes[0], &net.state);
    fire(&mut driver);
    for input in [
        proposal,
        net.vote(1, Prevote, 0, &other),
        net.vote(1, Prevote, 0, &block),
        net.vote(2, Prevote, 0, &block),
        net.vote(3, Prevote, 0, &block),
    ] {
        driver.handle(input).unwrap();
    }
    fire(&mut driver);
    let claim = Input::PeerMaj23 {
        height: 1,
        round: 0,
        vote_type: Prevote,
        block_id: block.clone(),
        peer: "peer".into(),
    };
    for input in parts.into_iter().chain([claim.clone(), claim]) {
        driver.handle(input).unwrap();
    }
    assert_eq!(lock(&driver), (-1, None));
    driver.handle(net.vote(1, Prevote, 0, &block)).unwrap();
    send_own(&mut driver);
    assert_eq!(lock(&driver), (0, Some(block.clone())));
    drop(driver);

    let mut driver = start(&net.homes[0], &net.state);
    assert_eq!(lock(&driver), (0, Some(block.clone())));
    send_own(&mut driver);
    // The others are in round 1 and have not agreed on anything.
    for input in [
        net.vote(1, Prevote, 1, &other),
        net.vote(2, Prevote, 1, &BlockId::default()),
        net.vote(3, Prevote, 1, &BlockId::default()),
    ] {
        driver.handle(input).unwrap();
    }
    send_own(&mut driver);
    assert_eq!(driver.machine.round_state().round, 1);
    if driver.machine.round_state().step == Step::Propose {
        fire(&mut driver);
    }
    let rs = driver.machine.round_state();
    let ours = rs.votes.prevotes(1).unwrap().votes()[me].clone();
    assert_eq!(ours.expect("our prevote").block_id, block);

    let logged = driver.read_log().unwrap().unwrap();
    let claims = logged
        .iter()
        .filter(|input| matches!(input, Input::PeerMaj23 { .. }));
    assert_eq!(claims.count(), 1, "the second one changes nothing");
}

/// One step can sign our precommit and commit the block. The precommit is then
/// logged after the end of its height, and must not count for the next one.
#[test]
fn restarts_after_a_precommit_logged_behind_its_height() {
    use VoteType::{Precommit, Prevote};
    let net = Four::new();
    let (proposal, parts, block) = net.proposal();
    let home = &net.homes[0];
    let mut driver = start(home, &net.state);
    fire(&mut driver);
    for input in [proposal].into_iter().chain(parts) {
        driver.handle(input).unwrap();
    }
    send_own(&mut driver);
    for by in 1..4 {
        driver.handle(net.vote(by, Prevote, 0, &block)).unwrap();
    }
    send_own(&mut driver);
    assert_eq!(lock(&driver), (0, Some(block.clone())));
    for by in 1..4 {
        driver.handle(net.vote(by, Prevote, 1, &block)).unwrap();
    }
    let rs = driver.machine.round_state();
    assert_eq!((rs.round, rs.step), (1, Step::Propose));
    for by in 1..4 {
        driver.handle(net.vote(by, Precommit, 1, &block)).unwrap();
    }
    assert_eq!(home.store.height().unwrap(), 1);
    send_own(&mut driver);
    drop(driver);

    // The case that this test is about.
    let mut log = Wal::open(home.parts(false, Box::new(|_, _| {})).log)
        .unwrap()
        .after_end_height(1)
        .unwrap()
        .unwrap();
    let mut late = false;
    while let Some(entry) = log.next_entry().unwrap() {
        if let Some(Input::Vote { vote, peer: None }) =
            record::to_input(entry.record)
        {
            late |= vote.height == 1 && vote.block_id == block;
        }
    }
    assert!(late, "our precommit is not behind the end of its height");

    let state = home.store.state().unwrap().unwrap();
    let driver = start(home, &state);
    assert_eq!(driver.machine.round_state().height, 2);
    assert_eq!(lock(&driver), (-1, None));
}

/// With `skip_timeout_commit`, a commit with the votes of all validators starts
/// the next round 0 at once, without a timeout. A restart starts it too, so it
/// takes what the log has for round 1.
#[test]
fn a_restart_starts_a_round_that_had_no_timeout() {
    use VoteType::{Precommit, Prevote};
    let config = Config {
        skip_timeout_commit: true,
        ..config(Duration::from_secs(1000))
    };
    let net = Four::new();
    let (proposal, parts, block) = net.proposal();
    let home = &net.homes[0];
    let mut driver = start_with(home, &net.state, config.clone());
    fire(&mut driver);
    for input in [proposal].into_iter().chain(parts) {
        driver.handle(input).unwrap();
    }
    send_own(&mut driver);
    for by in 1..4 {
        driver.handle(net.vote(by, Prevote, 0, &block)).unwrap();
    }
    send_own(&mut driver);
    // Only the last vote makes +2/3.
    for (by, id) in [(1, &block), (2, &BlockId::default()), (3, &block)] {
        driver.handle(net.vote(by, Precommit, 0, id)).unwrap();
    }
    let peer = "peer".to_string();
    let claim = Input::PeerMaj23 {
        height: 2,
        round: 1,
        vote_type: Prevote,
        block_id: block.clone(),
        peer: peer.clone(),
    };
    driver.handle(claim).unwrap();
    let has_claim = |driver: &Driver| {
        let rs = driver.machine.round_state();
        assert_eq!((rs.height, rs.round), (2, 0));
        assert_ne!(rs.step, Step::NewHeight);
        let votes = rs.votes.prevotes(1).expect("round 1 is tracked");
        !votes.is_new_claim(&peer, &block)
    };
    assert!(has_claim(&driver));
    drop(driver);

    let state = home.store.state().unwrap().unwrap();
    let driver = start_with(home, &state, config);
    assert!(has_claim(&driver));
}

#[path = "stop_test.rs"]
mod stop;
