//! `pool TXS TXBYTES INCLUDED ROUNDS` times the pool and counts what it
//! allocates, on an application that accepts everything. It prints the same
//! lines as `testdata/gobench`, which does the same work in Go.

use std::alloc::{GlobalAlloc, Layout, System};
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
use std::sync::Arc;
use std::time::Instant;

use nibiru_bft::{TxLimits, TxPool};
use nibiru_bft_mempool::{Config, Pool};
use nibiru_bft_types::proto::abci::*;
use nibiru_bft_types::Bytes;
use nibiru_node_abci::Application;

struct Counting;

static ALLOCATIONS: AtomicU64 = AtomicU64::new(0);
static BYTES: AtomicU64 = AtomicU64::new(0);

// SAFETY: passes every call on to the system allocator.
unsafe impl GlobalAlloc for Counting {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        ALLOCATIONS.fetch_add(1, Relaxed);
        BYTES.fetch_add(layout.size() as u64, Relaxed);
        System.alloc(layout)
    }
    unsafe fn dealloc(&self, at: *mut u8, layout: Layout) {
        System.dealloc(at, layout)
    }
}

#[global_allocator]
static COUNTING: Counting = Counting;

struct Nothing;

type AppResult<T> = Result<T, nibiru_node_types::Error>;

impl Application for Nothing {
    fn info(&self, _: RequestInfo) -> AppResult<ResponseInfo> {
        Ok(Default::default())
    }
    fn query(&self, _: RequestQuery) -> AppResult<ResponseQuery> {
        Ok(Default::default())
    }
    fn check_tx(&self, _: RequestCheckTx) -> AppResult<ResponseCheckTx> {
        Ok(Default::default())
    }
    fn init_chain(&self, _: RequestInitChain) -> AppResult<ResponseInitChain> {
        Ok(Default::default())
    }
    fn finalize_block(
        &self,
        _: RequestFinalizeBlock,
    ) -> AppResult<ResponseFinalizeBlock> {
        Ok(Default::default())
    }
    fn commit(&self, _: RequestCommit) -> AppResult<ResponseCommit> {
        Ok(Default::default())
    }
}

/// Prints the cost for each of `count` transactions.
fn measure<T>(name: &str, count: usize, work: impl FnOnce() -> T) -> T {
    let (allocations, bytes) = (ALLOCATIONS.load(Relaxed), BYTES.load(Relaxed));
    let started = Instant::now();
    let result = work();
    let nanos = started.elapsed().as_nanos() as f64;
    let allocations = ALLOCATIONS.load(Relaxed) - allocations;
    let bytes = BYTES.load(Relaxed) - bytes;
    let each = |total: f64| total / count as f64;
    println!(
        "rust {name:8} {:7.0} ns/tx {:6.2} allocs/tx {:7.0} B/tx",
        each(nanos),
        each(allocations as f64),
        each(bytes as f64)
    );
    result
}

fn main() {
    let args: Vec<usize> = std::env::args()
        .skip(1)
        .map(|arg| arg.parse().expect("a number"))
        .collect();
    let [count, size, included, rounds] = args[..] else {
        panic!("usage: pool TXS TXBYTES INCLUDED ROUNDS");
    };
    let limits = TxLimits {
        max_bytes: 100 << 20,
        max_gas: -1,
    };
    for _ in 0..rounds {
        let config = Config {
            size: count,
            cache_size: 2 * count,
            ..Config::default()
        };
        let pool = Pool::new(Arc::new(Nothing), config, 0, limits);
        let txs: Vec<Bytes> = (0..count as u64)
            .map(|n| {
                let mut tx = vec![0; size];
                tx[..8].copy_from_slice(&n.to_be_bytes());
                tx.into()
            })
            .collect();
        measure("check", count, || {
            for tx in &txs {
                pool.check_tx(tx.clone(), None).expect("accepted");
            }
        });
        let all = measure("reap", count, || pool.reap(limits.max_bytes, -1));
        assert_eq!(all.len(), count);
        let results = vec![ExecTxResult::default(); included];
        measure("update", count, || {
            pool.lock()
                .update(1, &all[..included], &results, limits)
                .expect("updated");
        });
        assert_eq!(pool.size().0, count - included);
    }
}
