//! Measures the store on a real file, up to the size of mainnet state.
//!
//!     cargo bench -p nibiru-node-store --bench store -- [percent] [blocks]
//!
//! 100 percent is the state at mainnet height 52,622,259: 8.13 million records
//! and 1.0 GB of keys and values. The default is 2 percent. Each phase runs in
//! its own process, so that peak memory belongs to that phase alone.

use std::fs;
use std::path::Path;
use std::process::Command;
use std::time::{Duration, Instant};

use nibiru_node_commitment::{app_hash, Builder};
use nibiru_node_store::snapshot::{export, Item, ItemReader, ItemWriter};
use nibiru_node_store::{store_key, FlatStore};
use nibiru_node_types::{Batch, KvRead, StateStore};
use nibiru_std::proto::cosmos::base::snapshots::v1beta1 as pb;

/// Name, live records, key length and value length. The five largest stores
/// have their mainnet counts and mean record sizes; `other` stands for the
/// remaining 23. How a record divides into key and value is a guess.
const STORES: [(&str, u64, usize, usize); 6] = [
    ("acc", 1_521_757, 21, 81),
    ("bank", 1_637_256, 28, 12),
    ("other", 412_827, 24, 109),
    ("slashing", 1_239_622, 22, 8),
    ("staking", 148_761, 40, 741),
    ("wasm", 3_167_377, 60, 125),
];
const HEIGHT: u64 = 1;

struct Rng(u64);

impl Rng {
    fn below(&mut self, n: u64) -> u64 {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        self.0 % n
    }
}

/// Bytes that do not compress.
fn noise(seed: u64, len: usize) -> Vec<u8> {
    let mut rng = Rng(seed.wrapping_mul(0x9E37_79B9_7F4A_7C15) | 1);
    let words =
        (0..len.div_ceil(8)).flat_map(|_| rng.below(u64::MAX).to_be_bytes());
    words.take(len).collect()
}

/// The state, `percent` of mainnet's size.
struct Shape {
    percent: u64,
}

impl Shape {
    fn count(&self, store: usize) -> u64 {
        STORES[store].1 * self.percent / 100
    }

    fn total(&self) -> u64 {
        (0..STORES.len()).map(|s| self.count(s)).sum()
    }

    /// Record `i` of a store. Keys ascend with `i` and are spread evenly.
    fn key(&self, store: usize, i: u64) -> Vec<u8> {
        let step = u64::MAX / self.count(store);
        [
            &(i * step).to_be_bytes()[..],
            &noise(i, STORES[store].2 - 8),
        ]
        .concat()
    }

    /// A state key chosen evenly from all records, and its value length.
    fn pick(&self, rng: &mut Rng) -> (Vec<u8>, usize) {
        let mut i = rng.below(self.total());
        let mut store = 0;
        while i >= self.count(store) {
            i -= self.count(store);
            store += 1;
        }
        (
            store_key(STORES[store].0, &self.key(store, i)),
            STORES[store].3,
        )
    }

    fn batch(&self, rng: &mut Rng, changes: usize) -> Batch {
        (0..changes)
            .map(|_| {
                let (key, len) = self.pick(rng);
                (key, Some(noise(rng.below(u64::MAX), len)))
            })
            .collect()
    }
}

fn main() {
    let args: Vec<String> = std::env::args()
        .skip(1)
        .filter(|a| a != "--bench")
        .collect();
    if let [phase, path, percent, blocks] = &args[..] {
        let shape = Shape {
            percent: percent.parse().unwrap(),
        };
        let path = Path::new(path);
        match &phase[..] {
            "load" => load(path, &shape),
            "commit55" => commits(path, &shape, blocks.parse().unwrap(), 55),
            "commit1000" => {
                commits(path, &shape, blocks.parse().unwrap(), 1_000)
            }
            "read" => read(path, &shape),
            "export" => export_snapshot(path),
            "prune" => prune(path),
            "crash" => crash(path, &shape),
            "open" => drop(open(path)),
            "verify" => verify(path),
            _ => panic!("unknown phase {phase}"),
        }
        println!(
            "{:<38} {} MiB",
            format!("peak memory, {phase}"),
            peak_memory()
        );
        return;
    }
    let percent = args.first().map_or("2", |a| a);
    let blocks = args.get(1).map_or("60", |a| a);
    let shape = Shape {
        percent: percent.parse().unwrap(),
    };
    println!("{} records, {percent}% of mainnet state", shape.total());

    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("state.redb");
    let phase = |name: &str| {
        let status = Command::new(std::env::current_exe().unwrap())
            .args([name, path.to_str().unwrap(), percent, blocks])
            .status()
            .unwrap();
        assert_eq!(status.success(), name != "crash", "{name}");
    };
    for name in [
        "load",
        "commit55",
        "commit1000",
        "read",
        "export",
        "prune",
        "crash",
    ] {
        phase(name);
    }
    phase("open");
    phase("crash");
    drop_page_cache(&path);
    println!("-- the same with nothing cached by the system");
    phase("open");
    phase("verify");
}

/// Restores the state from a snapshot stream, as a joining node does.
fn load(path: &Path, shape: &Shape) {
    let records = |store: usize| {
        (0..shape.count(store))
            .map(move |i| (shape.key(store, i), noise(!i, STORES[store].3)))
    };
    let checksums = (0..STORES.len())
        .map(|s| {
            let mut sum = Builder::new(STORES[s].0);
            records(s).for_each(|(k, v)| sum.add(k, v).unwrap());
            (STORES[s].0.to_string(), sum.finish().checksum())
        })
        .collect();
    let hash = app_hash(&checksums);

    let (input, output) = std::io::pipe().unwrap();
    let store = open(path);
    let (took, ()) = std::thread::scope(|scope| {
        scope.spawn(|| {
            let mut out = ItemWriter::new(output);
            for (s, (name, ..)) in STORES.iter().enumerate() {
                let name = name.to_string();
                out.write(Item::Store(pb::SnapshotStoreItem { name }))
                    .unwrap();
                for (key, value) in records(s) {
                    let (key, value) = (key.into(), value.into());
                    out.write(Item::Kv(pb::SnapshotKvItem { key, value }))
                        .unwrap();
                }
            }
            drop(out.finish().unwrap());
        });
        let mut items = ItemReader::new(input);
        time(|| store.restore(HEIGHT, hash, &mut items, |_| Ok(())).unwrap())
    });
    line("restore, limited by compression", took);
    drop(store);
    println!(
        "{:<38} {} MiB",
        "file",
        fs::metadata(path).unwrap().len() >> 20
    );
}

/// Mainnet changes about 55 keys in a block. 1,000 is a stress case.
fn commits(path: &Path, shape: &Shape, blocks: u64, changes: usize) {
    let store = open(path);
    let rng = &mut Rng(42 + store.height());
    let before = written();
    let times = (0..blocks).map(|_| {
        let batch = shape.batch(rng, changes);
        time(|| store.commit(store.height() + 1, batch).unwrap()).0
    });
    report(&format!("commit {changes} changes"), times.collect());
    println!(
        "{:<38} {} B",
        "  written per block",
        (written() - before) / blocks
    );
}

fn read(path: &Path, shape: &Shape) {
    let store = open(path);
    let rng = &mut Rng(42);
    let latest = store.latest().unwrap();
    let old = store.at(HEIGHT).unwrap();
    for (name, view) in [("latest", &latest), ("oldest height", &old)] {
        let gets = (0..20_000).map(|_| {
            let key = shape.pick(rng).0;
            time(|| view.get(&key).unwrap().unwrap()).0
        });
        report(&format!("get, {name}"), gets.collect());
        for (way, reverse) in [("forward", false), ("reverse", true)] {
            let scans = (0..500).map(|_| {
                let at = shape.pick(rng).0;
                let (from, to) = if reverse {
                    (None, Some(&at[..]))
                } else {
                    (Some(&at[..]), None)
                };
                time(|| view.range(from, to, reverse).unwrap().take(100).count())
                    .0
            });
            report(&format!("scan 100 {way}, {name}"), scans.collect());
        }
    }
}

fn export_snapshot(path: &Path) {
    let view = open(path).latest().unwrap();
    let mut out = ItemWriter::new(std::io::sink());
    line(
        "export a snapshot",
        time(|| export(&view, &mut out).unwrap()).0,
    );
}

fn prune(path: &Path) {
    let store = open(path);
    let tip = store.height();
    line(
        "prune all history",
        time(|| while !store.prune(tip, 10_000).unwrap() {}).0,
    );
}

/// Commits one block and dies without closing the database.
fn crash(path: &Path, shape: &Shape) {
    let store = FlatStore::open(path, &STORES.map(|s| s.0)).unwrap();
    let batch = shape.batch(&mut Rng(1 + store.height()), 1_000);
    store.commit(store.height() + 1, batch).unwrap();
    std::process::abort();
}

fn verify(path: &Path) {
    let store = open(path);
    line("verify every record", time(|| store.verify().unwrap()).0);
}

fn open(path: &Path) -> FlatStore {
    let (took, store) =
        time(|| FlatStore::open(path, &STORES.map(|s| s.0)).unwrap());
    line("open", took);
    store
}

fn time<T>(f: impl FnOnce() -> T) -> (Duration, T) {
    let start = Instant::now();
    let out = f();
    (start.elapsed(), out)
}

fn line(name: &str, took: Duration) {
    println!("{name:<38} {took:.1?}");
}

fn report(name: &str, mut times: Vec<Duration>) {
    times.sort();
    let at = |q: usize| times[(times.len() - 1) * q / 100];
    println!("{name:<38} p50 {:>9.1?}  p99 {:>9.1?}", at(50), at(99));
}

/// A number from a `name: value` file under `/proc/self`.
fn proc_value(file: &str, name: &str) -> u64 {
    let text = fs::read_to_string(format!("/proc/self/{file}")).unwrap();
    let line = text.lines().find_map(|l| l.strip_prefix(name)).unwrap();
    line.split_whitespace().next().unwrap().parse().unwrap()
}

fn peak_memory() -> u64 {
    proc_value("status", "VmHWM:") >> 10
}

/// Bytes this process has sent to disk.
fn written() -> u64 {
    proc_value("io", "write_bytes:")
}

/// Drops the file's pages from the system's cache.
fn drop_page_cache(path: &Path) {
    let input = format!("if={}", path.display());
    let status = Command::new("dd")
        .args([&input, "iflag=nocache", "count=0", "status=none"])
        .status()
        .unwrap();
    assert!(status.success());
}
