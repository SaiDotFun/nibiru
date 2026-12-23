//! Times commits, reads and recovery on a real file.
//!
//!     cargo bench -p nibiru-node-store -- [records] [blocks] [changes]
//!
//! The run ends with an abort in a child process, to time opening the database
//! after a crash.

use std::path::Path;
use std::process::Command;
use std::time::{Duration, Instant};

use nibiru_node_commitment::{Change, Summary};
use nibiru_node_store::snapshot::{export, ItemReader, ItemWriter};
use nibiru_node_store::{store_key, FlatStore};
use nibiru_node_types::{Batch, KvRead, StateStore};

const STORES: [&str; 2] = ["bank", "wasm"];
const CHILD: &str = "crash-child";

struct Rng(u64);

impl Rng {
    fn below(&mut self, n: u64) -> u64 {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        self.0 % n
    }
}

/// Keys scattered over the store, as contract addresses and hashes are.
fn key(i: u64) -> Vec<u8> {
    let scattered = i.wrapping_mul(0x9E37_79B9_7F4A_7C15).to_be_bytes();
    store_key("wasm", &[&scattered[..], &[7; 24]].concat())
}

fn batch(rng: &mut Rng, records: u64, changes: u64) -> Batch {
    (0..changes)
        .map(|_| (key(rng.below(records)), Some(rng.below(u64::MAX).to_be_bytes().repeat(16))))
        .collect()
}

fn report(name: &str, mut times: Vec<Duration>) {
    times.sort();
    let at = |q: usize| times[(times.len() - 1) * q / 100];
    println!("{name:<34} p50 {:>10.1?}  p99 {:>10.1?}", at(50), at(99));
}

fn time<T>(f: impl FnOnce() -> T) -> (Duration, T) {
    let start = Instant::now();
    let out = f();
    (start.elapsed(), out)
}

fn main() {
    let args: Vec<String> =
        std::env::args().skip(1).filter(|a| a != "--bench").collect();
    if args.first().is_some_and(|a| a == CHILD) {
        return crash(Path::new(&args[1]), args[2].parse().unwrap());
    }
    let arg = |i: usize, default| args.get(i).map_or(default, |a| a.parse().unwrap());
    let (records, blocks, changes) = (arg(0, 200_000), arg(1, 60), arg(2, 1_000));
    println!("{records} records of 40 + 128 bytes, {blocks} blocks of {changes} changes");

    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("state.redb");
    let rng = &mut Rng(42);
    let store = FlatStore::open(&path, &STORES).unwrap();

    let all = (0..records).map(|i| (key(i), Some(vec![i as u8; 128]))).collect();
    println!("{:<34} {:?}", "first commit", time(|| store.commit(1, all).unwrap()).0);

    let commits = (2..2 + blocks)
        .map(|h| {
            let batch = batch(rng, records, changes);
            time(|| store.commit(h, batch).unwrap()).0
        })
        .collect();
    report("commit", commits);

    let changed: Vec<Change> = batch(rng, records, changes)
        .into_iter()
        .map(|(key, new)| Change { key, old: Some(vec![1; 128]), new })
        .collect();
    let mut sum = Summary::default();
    let hashes = (0..50).map(|_| time(|| sum.apply("wasm", &changed)).0).collect();
    report("hash the changes of one block", hashes);

    let latest = store.latest().unwrap();
    let old = store.at(2).unwrap();
    for (name, view) in [("latest", &latest), ("oldest height", &old)] {
        let gets = (0..20_000)
            .map(|_| {
                let key = key(rng.below(records));
                time(|| view.get(&key).unwrap().unwrap()).0
            })
            .collect();
        report(&format!("get, {name}"), gets);
        for reverse in [false, true] {
            let scans = (0..500)
                .map(|_| {
                    let start = key(rng.below(records));
                    let (from, to) =
                        if reverse { (None, Some(&start[..])) } else { (Some(&start[..]), None) };
                    time(|| view.range(from, to, reverse).unwrap().take(100).count()).0
                })
                .collect();
            let way = if reverse { "reverse" } else { "forward" };
            report(&format!("scan 100 {way}, {name}"), scans);
        }
    }
    let (took, snapshot) = time(|| {
        let mut out = ItemWriter::new(Vec::new());
        export(&latest, &mut out).unwrap();
        out.finish().unwrap()
    });
    println!("{:<34} {took:?}, {} MiB", "export a snapshot", snapshot.len() >> 20);
    let target = FlatStore::open(dir.path().join("restored.redb"), &STORES).unwrap();
    let mut items = ItemReader::new(&snapshot[..]);
    let (took, restored) =
        time(|| target.restore(store.height(), store.app_hash(), &mut items, |_| Ok(())));
    restored.unwrap();
    println!("{:<34} {took:?}", "restore it");
    drop((latest, old, target));

    println!("{:<34} {:?}", "verify", time(|| store.verify().unwrap()).0);
    let cutoff = store.height();
    let (took, ()) = time(|| while !store.prune(cutoff, 10_000).unwrap() {});
    println!("{:<34} {took:?}", "prune all history");
    drop(store);
    println!("{:<34} {} MiB", "file", path.metadata().unwrap().len() >> 20);

    let status = Command::new(std::env::current_exe().unwrap())
        .arg(CHILD)
        .arg(&path)
        .arg(records.to_string())
        .status()
        .unwrap();
    assert!(!status.success(), "the child should abort");
    let (took, store) = time(|| FlatStore::open(&path, &STORES).unwrap());
    assert_eq!(store.height(), cutoff + 1);
    println!("{:<34} {took:?}", "open after a crash");
    drop(store);
    let (took, _) = time(|| FlatStore::open(&path, &STORES).unwrap());
    println!("{:<34} {took:?}", "open after a clean stop");
}

/// Commits once and dies without closing the database.
fn crash(path: &Path, records: u64) {
    let store = FlatStore::open(path, &STORES).unwrap();
    let batch = batch(&mut Rng(1), records, 1_000);
    store.commit(store.height() + 1, batch).unwrap();
    std::process::abort();
}
