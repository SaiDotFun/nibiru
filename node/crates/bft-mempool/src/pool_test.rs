use std::sync::atomic::Ordering::SeqCst;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft::{TxLimits, TxPool};
use nibiru_bft_types::proto::abci::ExecTxResult;
use nibiru_bft_types::Bytes;

use crate::testapp::App;
use crate::{Config, Pool, Rejected};

const NO_LIMITS: TxLimits = TxLimits {
    max_bytes: i64::MAX,
    max_gas: -1,
};

fn pool(config: Config) -> (Arc<App>, Pool) {
    let app = Arc::new(App::default());
    (app.clone(), Pool::new(app, config, 0, NO_LIMITS))
}

/// Each has 20 bytes, and 22 in a block.
fn tx(n: usize) -> Bytes {
    format!("{n:020}").into()
}

fn add(pool: &Pool, txs: std::ops::Range<usize>) {
    for n in txs {
        assert_eq!(pool.check_tx(tx(n), None).unwrap().code, 0);
    }
}

fn all(pool: &Pool) -> Vec<Bytes> {
    pool.reap(-1, -1)
}

fn apply(pool: &Pool, height: i64, txs: &[Bytes], code: u32, limits: TxLimits) {
    let result = ExecTxResult {
        code,
        ..Default::default()
    };
    let results = vec![result; txs.len()];
    pool.lock().update(height, txs, &results, limits).unwrap();
}

/// The table of Go's `TestReapMaxBytesMaxGas`.
#[test]
fn reaps_within_both_limits() {
    let (_, pool) = pool(Config::default());
    add(&pool, 0..20);
    for (max_bytes, max_gas, want) in [
        (-1, -1, 20),
        (-1, 0, 0),
        (-1, 10, 10),
        (-1, 30, 20),
        (0, -1, 0),
        (0, 10, 0),
        (10, 10, 0),
        (24, 10, 1),
        (240, 5, 5),
        (240, -1, 10),
        (240, 10, 10),
        (240, 15, 10),
        (20_000, -1, 20),
        (20_000, 5, 5),
        (20_000, 30, 20),
    ] {
        let got = pool.reap(max_bytes, max_gas);
        let first: Vec<_> = (0..want).map(tx).collect();
        assert_eq!(got, first, "{max_bytes} bytes, {max_gas} gas");
    }
    assert_eq!(pool.size(), (20, 400), "reaping takes nothing out");
}

/// The table of Go's `TestMempoolFilters`.
#[test]
fn refuses_what_does_not_fit_a_block() {
    let max = i64::MAX;
    for (max_bytes, max_gas, fits) in [
        (10, -1, false),
        (22, -1, true),
        (max, 0, false),
        (max, 1, true),
        (max, 3000, true),
        (10, 20, false),
        (30, 20, true),
        (22, 1, true),
        (22, 0, false),
    ] {
        let (_, pool) = pool(Config::default());
        let limits = TxLimits { max_bytes, max_gas };
        apply(&pool, 1, &[], 0, limits);
        let added = pool.check_tx(tx(0), None).is_ok();
        assert_eq!(added, fits, "{limits:?}");
        assert_eq!(pool.size().0, usize::from(fits));
    }
}

#[test]
fn stops_at_its_own_limits() {
    let full = |r| matches!(r, Err(Rejected::Full { .. }));
    let (app, by_count) = pool(Config {
        size: 2,
        ..Config::default()
    });
    add(&by_count, 0..2);
    assert!(full(by_count.check_tx(tx(2), None)));
    assert_eq!(app.checked.load(SeqCst), 2, "the application is not asked");
    // It was not remembered, so it can come in later.
    apply(&by_count, 1, &[tx(0)], 0, NO_LIMITS);
    add(&by_count, 2..3);
    assert_eq!(all(&by_count), [tx(1), tx(2)]);

    let (_, by_bytes) = pool(Config {
        max_txs_bytes: 50,
        ..Config::default()
    });
    add(&by_bytes, 0..2);
    assert!(full(by_bytes.check_tx(tx(2), None)));

    let (_, small) = pool(Config {
        max_tx_bytes: 19,
        ..Config::default()
    });
    let refused = small.check_tx(tx(0), None);
    assert!(matches!(refused, Err(Rejected::TooLarge { .. })));
}

#[test]
fn asks_the_application_once() {
    let (app, pool) = pool(Config::default());
    let seen = |r| matches!(r, Err(Rejected::Seen));
    add(&pool, 0..1);
    assert!(seen(pool.check_tx(tx(0), None)));
    // Also after it was in a block, here or only in the block.
    apply(&pool, 1, &[tx(0), tx(1)], 0, NO_LIMITS);
    assert_eq!(pool.size(), (0, 0));
    assert!(seen(pool.check_tx(tx(0), None)));
    assert!(seen(pool.check_tx(tx(1), None)));
    assert_eq!(app.checked.load(SeqCst), 1);
}

#[test]
fn a_refused_transaction_can_come_again_unless_configured() {
    for keep in [false, true] {
        let (app, pool) = pool(Config {
            keep_invalid_txs_in_cache: keep,
            ..Config::default()
        });
        app.invalid.lock().unwrap().insert(tx(0));
        assert_eq!(pool.check_tx(tx(0), None).unwrap().code, 1);
        assert_eq!(pool.size().0, 0);
        app.invalid.lock().unwrap().clear();
        assert_eq!(pool.check_tx(tx(0), None).is_ok(), !keep);
        // The same for one that failed in a block.
        add(&pool, 1..2);
        apply(&pool, 1, &[tx(1)], 1, NO_LIMITS);
        assert_eq!(pool.check_tx(tx(1), None).is_ok(), !keep);
    }
}

#[test]
fn checks_the_rest_again_after_a_block() {
    let (app, pool) = pool(Config::default());
    add(&pool, 0..5);
    app.invalid.lock().unwrap().insert(tx(3));
    apply(&pool, 1, &[tx(1)], 0, NO_LIMITS);
    assert_eq!(all(&pool), [tx(0), tx(2), tx(4)]);
    assert_eq!(pool.size(), (3, 60));
    // Smaller blocks: nothing fits any more.
    let small = TxLimits {
        max_bytes: 21,
        ..NO_LIMITS
    };
    apply(&pool, 2, &[], 0, small);
    assert_eq!(pool.size(), (0, 0));
}

#[test]
fn a_slow_recheck_ends_and_keeps_the_rest() {
    let app = Arc::new(App {
        slow: Some(Duration::from_millis(20)),
        ..App::default()
    });
    let config = Config {
        recheck_timeout: Duration::from_millis(50),
        ..Config::default()
    };
    let pool = Pool::new(app.clone(), config, 0, NO_LIMITS);
    add(&pool, 0..10);
    apply(&pool, 1, &[], 0, NO_LIMITS);
    assert_eq!(pool.size().0, 10);
    assert!((11..15).contains(&app.checked.load(SeqCst)));
}

#[test]
fn remembers_who_sent_a_transaction() {
    let (_, pool) = pool(Config::default());
    let [a, b] = [1, 2];
    pool.check_tx(tx(0), Some(a)).unwrap();
    assert!(pool.after(0, a).unwrap().peer_has_it);
    assert!(!pool.after(0, b).unwrap().peer_has_it);
    assert!(pool.check_tx(tx(0), Some(b)).is_err());
    assert!(pool.after(0, b).unwrap().peer_has_it);
    pool.forget(b);
    assert!(!pool.after(0, b).unwrap().peer_has_it);
    assert!(pool.after(1, a).is_none());
}

/// So that a small transaction does not keep the message it came in.
#[test]
fn holds_its_own_copy() {
    let (_, pool) = pool(Config::default());
    let message = Bytes::from(vec![7; 100_000]);
    pool.check_tx(message.slice(500..520), None).unwrap();
    assert!(!message.as_ptr_range().contains(&all(&pool)[0].as_ptr()));
}

/// Checks from several threads while blocks are applied. The application
/// fails if a new transaction is checked during a block.
#[test]
fn blocks_and_checks_exclude_each_other() {
    let (app, pool) = pool(Config::default());
    std::thread::scope(|s| {
        for thread in 0..4 {
            let pool = &pool;
            s.spawn(move || add(pool, thread * 500..(thread + 1) * 500));
        }
        for height in 1..=50 {
            let txs = pool.reap(440, -1);
            let mut guard = pool.lock();
            app.in_block.store(true, SeqCst);
            std::thread::sleep(Duration::from_micros(200));
            app.in_block.store(false, SeqCst);
            let results = vec![ExecTxResult::default(); txs.len()];
            guard.update(height, &txs, &results, NO_LIMITS).unwrap();
        }
    });
    let left = all(&pool);
    assert_eq!(pool.size(), (left.len(), left.len() * 20));
    apply(&pool, 51, &left, 0, NO_LIMITS);
    assert_eq!(pool.size(), (0, 0));
}

#[tokio::test]
async fn tells_when_there_is_something_to_propose() {
    let (_, pool) = pool(Config::default());
    let second = Duration::from_secs(1);
    let wait = tokio::time::timeout(second / 20, pool.not_empty());
    assert!(wait.await.is_err());
    let (waited, ()) =
        tokio::join!(tokio::time::timeout(second, pool.not_empty()), async {
            add(&pool, 0..1)
        });
    waited.unwrap();
}

#[test]
fn counts_invalid_transactions() {
    let (app, pool) = pool(Config::default());
    app.invalid.lock().unwrap().insert(tx(0));
    assert_eq!(pool.check_tx(tx(0), None).unwrap().code, 1);
    assert_eq!(pool.failed(), 1);

    add(&pool, 1..2);
    assert!(matches!(pool.check_tx(tx(1), None), Err(Rejected::Seen)));
    assert_eq!(pool.failed(), 1, "a known one is not invalid");

    let limits = TxLimits {
        max_gas: 0,
        ..NO_LIMITS
    };
    apply(&pool, 1, &[], 0, limits);
    let refused = pool.check_tx(tx(2), None);
    assert!(matches!(refused, Err(Rejected::Gas { .. })));
    assert_eq!(pool.failed(), 2);
}
