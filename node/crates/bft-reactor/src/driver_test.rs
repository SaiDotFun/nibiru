use nibiru_bft_consensus::Step;

use super::*;
use crate::testing::{config, genesis, Home};

fn runtime() -> tokio::runtime::Runtime {
    tokio::runtime::Builder::new_multi_thread().worker_threads(1).enable_time().build().unwrap()
}

/// Runs the only validator of a chain, which decides alone, until it fails.
fn run_until_failure(home: &Home, state: State) -> (Stopped, Arc<RoundState>) {
    let runtime = runtime();
    let parts = home.parts(false, Box::new(|_, _| {}));
    let (driver, inbox) = Driver::new(config(Duration::from_millis(10)), state, parts).unwrap();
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
    assert!(matches!(stopped, Stopped::Failed("extend our vote", _)), "{stopped}");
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
    assert!(matches!(stopped, Stopped::Failed("extend our vote", _)), "{stopped}");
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
    assert!(matches!(stopped, Stopped::Failed("extend our vote", _)), "{stopped}");
    assert_eq!(home.store.height().unwrap(), 1);
}

/// Without votes the height is never decided, but the node keeps running, and
/// ends when nobody can reach it.
#[test]
fn a_signer_that_refuses_does_not_stop_the_node() {
    let runtime = runtime();
    let home = Home::new();
    let state = genesis(&[&home], 0);
    let parts = home.parts(true, Box::new(|_, _| {}));
    let (driver, inbox) = Driver::new(config(Duration::ZERO), state, parts).unwrap();
    let Inbox { peers, control, mut state } = inbox;
    let handle = runtime.handle().clone();
    let thread = std::thread::spawn(move || driver.run(&handle));
    runtime.block_on(async {
        let prevote = state.wait_for(|rs| rs.step >= Step::Prevote);
        tokio::time::timeout(Duration::from_secs(10), prevote).await.unwrap().unwrap();
    });
    drop((peers, control));
    thread.join().unwrap().unwrap();
    assert_eq!(home.store.height().unwrap(), 0);
}
