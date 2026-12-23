use crate::backfill_test::{block, config, Rng, Source};
use crate::run;
use nibiru_search_store::Store;
use nibiru_search_types::SearchStore;
use std::io::{BufRead, BufReader, Write};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicU64};
use std::time::Duration;

const HEAD: u64 = 3000;
const PATH: &str = "BACKFILL_KILL_TEST_PATH";

/// Not a test by itself. `survives_sigkill` runs it in a child process.
#[test]
fn child() {
    let Ok(path) = std::env::var(PATH) else {
        return;
    };
    let store = Store::open_fjall(path, 1 << 20).unwrap();
    // Written directly, because the test harness captures `println!`.
    writeln!(std::io::stdout(), "\nopened").unwrap();
    let head = AtomicU64::new(HEAD);
    let seed = std::process::id().into();
    let mut live = Source::faulty(&head, seed);
    let mut archive = Source::faulty(&head, seed + 1);
    let stop = AtomicBool::new(false);
    run(&store, &mut live, &mut archive, &config(), &stop, &|_| ()).unwrap();
}

#[test]
fn survives_sigkill() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("index");
    let mut rng = Rng(42);
    let mut partial = 0;
    for kills in 0.. {
        assert!(kills < 500, "no progress");
        let mut child = Command::new(std::env::current_exe().unwrap())
            .args(["--exact", "kill_test::child"])
            .env(PATH, &path)
            .stdout(Stdio::piped())
            .spawn()
            .unwrap();
        let mut lines = BufReader::new(child.stdout.take().unwrap()).lines();
        assert!(lines.any(|line| line.unwrap() == "opened"), "no store");
        std::thread::sleep(Duration::from_millis(rng.below(80)));
        // SIGKILL on Unix.
        child.kill().unwrap();
        let status = child.wait().unwrap();
        assert_eq!(status.code(), None, "the child ended by itself: {status}");

        let store = Store::open_fjall(&path, 1 << 20).unwrap();
        let coverage = store.coverage().unwrap();
        for &(low, high) in &coverage {
            // Every advertised height is there, at both ends of each range.
            assert_eq!(store.block(low).unwrap(), Some(block(0, low)));
            assert_eq!(store.block(high).unwrap(), Some(block(0, high)));
        }
        if coverage == [(1, HEAD)] {
            break;
        }
        partial += u32::from(!coverage.is_empty());
    }
    assert!(partial >= 5, "only {partial} kills hit a running backfill");
    let store = Store::open_fjall(&path, 1 << 20).unwrap();
    for height in 1..=HEAD {
        assert_eq!(store.block(height).unwrap(), Some(block(0, height)));
    }
}
