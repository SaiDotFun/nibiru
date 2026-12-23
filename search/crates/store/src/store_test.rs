use std::io::{BufRead, BufReader, Write};
use std::path::Path;
use std::process::{Command, Stdio};
use std::time::Duration;

use nibiru_search_types::Attribute;

use super::*;

/// Small deterministic generator (SplitMix64).
struct Rng(u64);

impl Rng {
    fn below(&mut self, n: u64) -> u64 {
        self.0 = self.0.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mut z = self.0;
        z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        (z ^ (z >> 31)) % n
    }

    fn pick(&mut self, from: &[&str]) -> String {
        from[self.below(from.len() as u64) as usize].to_string()
    }
}

/// `a` + `b.c` and `a.b` + `c` join to the same string on purpose.
const KINDS: &[&str] = &["a", "a.b", "wasm", "tx", "block", ""];
const KEYS: &[&str] = &["b.c", "c", "sender", "hash", "height", ""];
const LONG: &str = "\"nibi1cr6tg4cjvux00pj6zjqkh6d0jzg7mksaywxyl3\"";
const VALUES: &[&str] = &["", "1", "12", "x", "\"x\"", " \"x\" ", r#""\u0078""#, "\"", LONG];

fn hash(height: u64) -> [u8; 32] {
    let mut out = [7; 32];
    out[..8].copy_from_slice(&height.to_be_bytes());
    out
}

fn events(rng: &mut Rng) -> Vec<Event> {
    let attribute = |rng: &mut Rng| Attribute {
        key: rng.pick(KEYS),
        value: rng.pick(VALUES),
        index: rng.below(4) > 0,
    };
    (0..rng.below(4))
        .map(|_| Event {
            kind: rng.pick(KINDS),
            attributes: (0..rng.below(5)).map(|_| attribute(rng)).collect(),
        })
        .collect()
}

fn block(height: u64) -> BlockRecord {
    let mut rng = Rng(height);
    let txs = (0..rng.below(4) as u32)
        .map(|index| TxRecord {
            index,
            // Few distinct hashes, so many are included more than once.
            hash: [rng.below(40) as u8; 32],
            bytes: vec![index as u8; 5],
            code: rng.below(3) as u32,
            codespace: "sdk".into(),
            data: vec![0, 255],
            log: "log".into(),
            info: String::new(),
            gas_wanted: -1,
            gas_used: i64::MAX,
            events: events(&mut rng),
        })
        .collect();
    BlockRecord {
        chain_id: "cataclysm-1".into(),
        height,
        time_unix_nanos: height as i64,
        hash: hash(height),
        parent_hash: hash(height - 1),
        txs,
        block_events: events(&mut rng),
    }
}

fn all_events(blocks: &[BlockRecord]) -> Vec<(Position, &Event)> {
    let mut out = Vec::new();
    for b in blocks {
        let block_events = b.block_events.iter().map(|e| (None, e)).enumerate();
        let at = |tx, i| Position { height: b.height, tx, event: Some(i as u32) };
        out.extend(block_events.map(|(i, (tx, e))| (at(tx, i), e)));
        for tx in &b.txs {
            out.extend(tx.events.iter().enumerate().map(|(i, e)| (at(Some(tx.index), i), e)));
        }
    }
    out
}

/// What Go puts in the transaction and block indexes.
fn go_indexes(position: &Position, kind: &str, a: &Attribute) -> bool {
    let joined = format!("{kind}.{}", a.key);
    let reserved: &[&str] =
        if position.tx.is_some() { &["tx.hash", "tx.height"] } else { &["block.height"] };
    a.index && !kind.is_empty() && !a.key.is_empty() && !reserved.contains(&joined.as_str())
}

fn check<E: Engine>(store: &Store<E>, blocks: &[BlockRecord]) {
    let model = all_events(blocks);
    let top = blocks.last().unwrap().height;
    for heights in [(0, u64::MAX), (top / 3, top / 2), (5, 5), (6, 5)] {
        let within = |p: &Position| heights.0 <= p.height && p.height <= heights.1;
        for reverse in [false, true] {
            let ordered = |mut v: Vec<Position>| {
                v.dedup();
                if reverse {
                    v.reverse();
                }
                v
            };
            // Selects events by a test on their attributes.
            let select = |test: &dyn Fn(&Position, &Event) -> bool| {
                let hits = model.iter().filter(|(p, e)| within(p) && test(p, e));
                ordered(hits.map(|(p, _)| *p).collect())
            };
            let got = |by| -> Vec<Position> {
                store.events(by, heights, reverse).unwrap().map(Result::unwrap).collect()
            };

            for kind in KINDS {
                assert_eq!(got(EventKey::Kind(kind)), select(&|_, e| e.kind == *kind));
                for key in KEYS {
                    let joined = format!("{kind}.{key}");
                    let same = |p: &Position, e: &Event, a: &Attribute| {
                        go_indexes(p, &e.kind, a) && format!("{}.{}", e.kind, a.key) == joined
                    };
                    for value in VALUES {
                        let found: Vec<_> = store
                            .positions(kind, key, value, heights, reverse)
                            .unwrap()
                            .map(Result::unwrap)
                            .collect();
                        let want = select(&|p, e| {
                            e.attributes.iter().any(|a| same(p, e, a) && a.value == *value)
                        });
                        assert_eq!(found, want, "{joined}={value} {heights:?} {reverse}");
                    }

                    for of in [EventsOf::Transactions, EventsOf::Blocks] {
                        let found: Vec<_> = store
                            .scan(of, kind, key, heights, reverse)
                            .unwrap()
                            .map(Result::unwrap)
                            .collect();
                        let order: Vec<_> = found.iter().map(|(p, _)| *p).collect();
                        assert!(order.is_sorted_by(|a, b| if reverse { a >= b } else { a <= b }));
                        let mut want: Vec<_> = model
                            .iter()
                            .filter(|(p, _)| {
                                within(p) && p.tx.is_some() == (of == EventsOf::Transactions)
                            })
                            .flat_map(|(p, e)| e.attributes.iter().map(move |a| (p, e, a)))
                            .filter(|(p, e, a)| same(p, e, a))
                            .map(|(p, _, a)| (*p, a.value.clone()))
                            .collect();
                        let mut found = found;
                        found.sort();
                        want.sort();
                        assert_eq!(found, want, "{joined} {heights:?} {reverse}");
                    }
                }
            }

            for key in KEYS.iter().filter(|k| !k.is_empty()) {
                let has = |e: &Event, test: &dyn Fn(&str) -> bool| {
                    e.attributes.iter().any(|a| a.key == *key && test(&a.value))
                };
                assert_eq!(got(EventKey::Key(key)), select(&|_, e| has(e, &|_| true)));
                for value in VALUES {
                    let raw = got(EventKey::Value { key, value });
                    assert_eq!(raw, select(&|_, e| has(e, &|v| v == *value)));
                    let json = got(EventKey::Json { key, value });
                    let want = select(&|_, e| has(e, &|v| json_string(v).as_deref() == Some(value)));
                    assert_eq!(json, want, "{key} json {value}");
                }
            }

            let found: Vec<_> =
                store.tx_positions(heights, reverse).unwrap().map(Result::unwrap).collect();
            let txs = blocks.iter().flat_map(|b| {
                b.txs.iter().map(|t| Position { height: b.height, tx: Some(t.index), event: None })
            });
            assert_eq!(found, ordered(txs.filter(within).collect()));
        }
    }

    for hash in 0..=40u8 {
        let included = blocks.iter().flat_map(|b| b.txs.iter().map(|t| (b.height, t)));
        let included: Vec<_> = included.filter(|(_, t)| t.hash == [hash; 32]).collect();
        let best = included.last();
        let found = store.tx_by_hash(&[hash; 32]).unwrap();
        assert_eq!(found, best.map(|(h, t)| (*h, (*t).clone())));
        for (h, t) in &included {
            let chosen = best.is_some_and(|(bh, bt)| bh == h && bt.index == t.index);
            assert_eq!(store.is_canonical(*h, t.index).unwrap(), chosen);
        }
    }
    for b in blocks {
        assert_eq!(store.block(b.height).unwrap().as_ref(), Some(b));
        let head = store.block_head(b.height).unwrap().unwrap();
        assert_eq!((head.tx_count as usize, &head.block_events), (b.txs.len(), &b.block_events));
        for t in &b.txs {
            assert_eq!(store.tx(b.height, t.index).unwrap().as_ref(), Some(t));
        }
        assert_eq!(store.tx(b.height, b.txs.len() as u32).unwrap(), None);
    }
    let missing = store.tx(top + 1, 0);
    assert!(matches!(missing, Err(Error::NotCovered { from, to }) if from == top + 1 && to == from));
}

/// Appends in the order a backfill below a live tail would, with repeats.
fn append_out_of_order<E: Engine>(store: &Store<E>, blocks: &[BlockRecord]) {
    let (below, above) = blocks.split_at(blocks.len() / 2);
    let mut above = above.chunks(3);
    for chunk in below.rchunks(7) {
        store.append(chunk).unwrap();
        if let Some(live) = above.next() {
            store.append(live).unwrap();
            store.append(live).unwrap();
        }
    }
    above.for_each(|live| store.append(live).unwrap());
}

fn matches_model<E: Engine>(open: impl Fn(&Path) -> Store<E>) {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("index");
    let blocks: Vec<_> = (1..=60).map(block).collect();
    let store = open(&path);
    append_out_of_order(&store, &blocks);
    assert_eq!(store.coverage().unwrap(), [(1, 60)]);
    check(&store, &blocks);
    drop(store);
    check(&open(&path), &blocks);
}

/// Fills one window and part of the next with many short runs, then joins them.
fn tidy_keeps_every_answer<E: Engine>(open: impl Fn(&Path) -> Store<E>) {
    let dir = tempfile::tempdir().unwrap();
    let store = open(&dir.path().join("index"));
    let blocks: Vec<_> = (1..=1100).map(block).collect();
    for chunk in blocks.chunks(90).rev() {
        assert!(!store.tidy().unwrap(), "tidied a window that is not complete");
        store.append(chunk).unwrap();
    }
    let count = |table| {
        let snapshot = store.engine().snapshot().unwrap();
        snapshot.range(table, &[], &[0xff; 40], false).unwrap().count()
    };
    let (runs, rows) = (count(Table::Run), count(Table::Posting));
    assert!(store.tidy().unwrap());
    assert!(!store.tidy().unwrap());
    // The runs of the unfinished second window stay.
    assert_eq!((runs, count(Table::Run)), (14, 2));
    assert!(count(Table::Posting) * 3 < rows);

    // One window, whatever the number of matches in it.
    let before = store.scanned();
    let found = store.positions("wasm", "sender", "x", (1, 1023), false).unwrap();
    assert!(found.count() > 10);
    assert_eq!(store.scanned() - before, 1);
    check(&store, &blocks);
}

fn redb(path: &Path) -> Store<Redb> {
    Store::open_redb(path, 64 << 20).unwrap()
}

fn fjall(path: &Path) -> Store<Fjall> {
    Store::open_fjall(path, 64 << 20).unwrap()
}

#[test]
fn redb_matches_model() {
    matches_model(redb);
}

#[test]
fn fjall_matches_model() {
    matches_model(fjall);
}

#[test]
fn redb_tidy() {
    tidy_keeps_every_answer(redb);
}

#[test]
fn fjall_tidy() {
    tidy_keeps_every_answer(fjall);
}

#[test]
fn compaction_keeps_every_answer() {
    let dir = tempfile::tempdir().unwrap();
    let blocks: Vec<_> = (1..=20).map(block).collect();
    let mut a = redb(&dir.path().join("redb"));
    a.append(&blocks).unwrap();
    a.engine_mut().compact().unwrap();
    check(&a, &blocks);
    let mut b = fjall(&dir.path().join("fjall"));
    b.append(&blocks).unwrap();
    b.engine_mut().compact().unwrap();
    check(&b, &blocks);
}

#[test]
fn conflicting_blocks_change_nothing() {
    let dir = tempfile::tempdir().unwrap();
    let store = redb(&dir.path().join("index"));
    store.append(&[block(10), block(12)]).unwrap();

    let mut other = block(10);
    other.hash = [1; 32];
    let mut unlinked = block(11);
    unlinked.parent_hash = [1; 32];
    let mut wrong_child = block(11);
    wrong_child.hash = [1; 32];
    for bad in [other, unlinked, wrong_child] {
        let height = bad.height;
        // The valid block before it must not be kept either.
        let result = store.append(&[block(9), bad]);
        assert!(matches!(result, Err(Error::Conflict(h)) if h == height));
        assert_eq!(store.coverage().unwrap(), [(10, 10), (12, 12)]);
        assert_eq!(store.block(9).unwrap(), None);
    }

    let mut foreign = block(11);
    foreign.chain_id = "nibiru-testnet-2".into();
    assert!(matches!(store.append(&[foreign]), Err(Error::Source(_))));
    let mut shuffled = (13..).map(block).find(|b| b.txs.len() > 1).unwrap();
    shuffled.txs.reverse();
    assert!(matches!(store.append(&[shuffled]), Err(Error::Source(_))));
    store.append(&[block(11)]).unwrap();
    assert_eq!(store.coverage().unwrap(), [(10, 12)]);
}

const CHILD: &str = "NIBIRU_SEARCH_STORE_TEST_CHILD";

/// Runs only as the child process of the kill tests.
#[test]
fn append_until_killed() {
    let Ok(spec) = std::env::var(CHILD) else { return };
    let (engine, path) = spec.split_once(':').unwrap();
    fn run<E: Engine>(store: Store<E>) {
        let from = store.coverage().unwrap().last().map_or(1, |r| r.1 + 1);
        for height in (from..).step_by(2) {
            store.append(&[block(height), block(height + 1)]).unwrap();
            // Written directly, because the test harness captures `println!`.
            writeln!(std::io::stdout(), "\ncommitted {}", height + 1).unwrap();
        }
    }
    match engine {
        "redb" => run(redb(Path::new(path))),
        _ => run(fjall(Path::new(path))),
    }
}

fn survives_kill<E: Engine>(name: &str, open: impl Fn(&Path) -> Store<E>) {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("index");
    let mut top = 0;
    for round in 0..5 {
        let mut child = Command::new(std::env::current_exe().unwrap())
            .args(["--exact", "store_test::append_until_killed"])
            .env(CHILD, format!("{name}:{}", path.display()))
            .stdout(Stdio::piped())
            .spawn()
            .unwrap();
        // The kill lands somewhere inside a later append.
        let mut acknowledged = BufReader::new(child.stdout.take().unwrap())
            .lines()
            .map_while(|line| line.ok())
            .filter_map(|line| line.strip_prefix("committed ")?.parse::<u64>().ok());
        let mut kept = acknowledged.nth(20 + 7 * round).unwrap();
        std::thread::sleep(Duration::from_micros(700 * round as u64));
        child.kill().unwrap();
        child.wait().unwrap();
        kept = acknowledged.last().unwrap_or(kept);

        let store = open(&path);
        let coverage = store.coverage().unwrap();
        assert_eq!(coverage.len(), 1, "{coverage:?}");
        assert!(kept > top);
        top = coverage[0].1;
        // One more append may have reached the disk before its acknowledgement.
        assert!(coverage[0].0 == 1 && (kept..=kept + 2).contains(&top), "{top} after {kept}");
        assert_eq!(top % 2, 0, "half of an append is visible");
        assert_eq!(store.block(top + 1).unwrap(), None);
    }
    let store = open(&path);
    let blocks: Vec<_> = (1..=top).map(block).collect();
    let last = &blocks[blocks.len().saturating_sub(20)..];
    for b in &blocks {
        assert_eq!(store.block(b.height).unwrap().as_ref(), Some(b));
    }
    // Every indexed event of the last blocks is there, and nothing above them.
    for (p, e) in all_events(last) {
        for a in e.attributes.iter().filter(|a| go_indexes(&p, &e.kind, a)) {
            let mut found =
                store.positions(&e.kind, &a.key, &a.value, (p.height, u64::MAX), false).unwrap();
            assert!(found.any(|f| f.unwrap() == p));
        }
    }
    assert_eq!(store.tx_positions((top + 1, u64::MAX), false).unwrap().count(), 0);
}

#[test]
fn redb_survives_kill() {
    survives_kill("redb", redb);
}

#[test]
fn fjall_survives_kill() {
    survives_kill("fjall", fjall);
}
