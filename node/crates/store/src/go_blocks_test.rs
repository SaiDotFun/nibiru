//! Replays the random blocks of `testdata/blocks.go` and compares with the Go
//! flat store: every app hash, reads at old heights before and after pruning,
//! and at the end every record.

use std::collections::BTreeSet;

use nibiru_node_types::{Batch, Error, KvRead, StateStore};
use redb::{Database, ReadableTable};
use serde::Deserialize;
use sha2::{Digest, Sha256};

use crate::key::{encode_prior, summary_key, LIVE};
use crate::testdisk::Disk;
use crate::testutil::Rng;
use crate::{store_key, FlatStore, Scoped};

const POOL: [&str; 7] = ["\u{1}", "a", "a\0", "acc", "bank", "bank2", "evm"];

#[derive(Deserialize)]
struct Case {
    seed: u64,
    first: u64,
    hashes: Vec<String>,
    reads: Vec<String>,
    records: String,
}

fn bytes(rng: &mut Rng, len: usize) -> Vec<u8> {
    (0..len).map(|_| rng.below(256) as u8).collect()
}

fn key(rng: &mut Rng) -> Vec<u8> {
    match rng.below(3) {
        0 => {
            let len = 1 + rng.below(3);
            (0..len)
                .map(|_| [0x00, 0x01, b'a', 0xFF][rng.below(4)])
                .collect()
        }
        1 => {
            let len = 1 + rng.below(40);
            bytes(rng, len)
        }
        _ => vec![0x10, rng.below(64) as u8],
    }
}

fn value(rng: &mut Rng) -> Vec<u8> {
    let len = match rng.below(8) {
        0 => 0,
        1 => rng.below(3000),
        _ => rng.below(60),
    };
    bytes(rng, len)
}

fn fixed(key: &[u8]) -> Vec<u8> {
    if key[0].is_multiple_of(3) {
        vec![]
    } else {
        key.repeat(2)
    }
}

fn db(disk: &Disk) -> Database {
    Database::builder()
        .create_with_backend(disk.clone())
        .unwrap()
}

fn replay(case: &Case) {
    let seed = case.seed;
    let rng = &mut Rng(seed);
    let disk = Disk::default();
    let first = 1 + rng.below(500) as u64;
    assert_eq!(first, case.first, "seed {seed}: the generators differ");
    let mut names: Vec<&str> = POOL
        .into_iter()
        .filter(|name| *name == "bank" || rng.below(2) == 0)
        .collect();
    let mut store = FlatStore::from_db(db(&disk), &names).unwrap();

    let mut oldest = first;
    let mut reads = case.reads.iter();
    for (i, want) in case.hashes.iter().enumerate() {
        if i > 0 {
            match rng.below(12) {
                0 => {
                    names = POOL
                        .into_iter()
                        .filter(|name| {
                            let has = names.contains(name);
                            has != (*name != "bank" && rng.below(3) == 0)
                        })
                        .collect();
                    drop(store);
                    store = FlatStore::upgrade_db(db(&disk), &names).unwrap();
                }
                1 => {
                    drop(store);
                    store = FlatStore::from_db(db(&disk), &names).unwrap();
                }
                _ => {}
            }
        }
        let mut batch = Batch::new();
        for _ in 0..rng.below(60) {
            let name = names[rng.below(names.len())];
            let key = key(rng);
            let new = match rng.below(10) {
                0..=2 => None,
                3..=5 => Some(fixed(&key)),
                _ => Some(value(rng)),
            };
            batch.insert(store_key(name, &key), new);
        }
        let tip = first + i as u64;
        let next = store.next_app_hash(tip, &batch).unwrap();
        assert_eq!(hex::encode(next), *want, "seed {seed}, block {i}: next");
        let hash = store.commit(tip, batch).unwrap();
        assert_eq!(hex::encode(hash), *want, "seed {seed}, block {i}");

        if rng.below(10) == 0 {
            let keep = rng.below(15) as u64;
            if tip >= first + keep {
                while !store.prune(tip - keep, 50).unwrap() {}
                oldest = oldest.max(tip - keep);
            }
        }
        if rng.below(6) == 0 || i + 1 == case.hashes.len() {
            assert!(matches!(store.at(oldest - 1), Err(Error::Pruned(_))));
            assert!(matches!(store.at(tip + 1), Err(Error::Invalid(_))));
            for _ in 0..3 {
                let height =
                    oldest + rng.below((tip - oldest + 1) as usize) as u64;
                let got = read_at(&store, height, rng);
                let want = reads.next().expect("Go read as many heights");
                assert_eq!(
                    got, *want,
                    "seed {seed}, tip {tip}, height {height}"
                );
            }
        }
    }
    assert!(reads.next().is_none());
    store.verify().unwrap();
    assert_eq!(
        records(&store, &names),
        case.records,
        "seed {seed}: records"
    );
}

/// Scans every store of the pool, also those not mounted now, and reads single
/// keys.
fn read_at(store: &FlatStore, height: u64, rng: &mut Rng) -> String {
    let view = store.at(height).unwrap();
    let mut sum = Sha256::new();
    for name in POOL {
        let kv = Scoped::new(&view, name);
        let mut scan = |start: Option<&[u8]>, end: Option<&[u8]>, reverse| {
            let mut count = 0u32;
            for record in kv.range(start, end, reverse).unwrap() {
                let (key, value) = record.unwrap();
                add(&mut sum, &key);
                add(&mut sum, &value);
                count += 1;
            }
            add(&mut sum, &count.to_be_bytes());
        };
        scan(None, None, false);
        scan(None, None, true);
        let (a, b) = (key(rng), key(rng));
        scan(Some(&a), Some(&b), false);
        scan(Some(&a), Some(&b), true);
        scan(Some(&a), None, true);
        scan(None, Some(&b), false);
        for _ in 0..4 {
            let value = kv.get(&key(rng)).unwrap();
            add(&mut sum, &encode_prior(value.as_deref()));
        }
    }
    hex::encode(sum.finalize())
}

fn add(sum: &mut Sha256, b: &[u8]) {
    sum.update((b.len() as u32).to_be_bytes());
    sum.update(b);
}

fn records(store: &FlatStore, names: &[&str]) -> String {
    let mut sum = Sha256::new();
    let table = store.latest().unwrap().table;
    let end = summary_key("");
    for record in table.range(&[LIVE][..]..&end[..]).unwrap() {
        let (key, value) = record.unwrap();
        add(&mut sum, key.value());
        add(&mut sum, value.value());
    }
    for name in names {
        add(&mut sum, name.as_bytes());
        let summary = table.get(&summary_key(name)[..]).unwrap().unwrap();
        add(&mut sum, summary.value());
    }
    hex::encode(sum.finalize())
}

fn replay_all(json: &str) -> usize {
    let cases: Vec<Case> = serde_json::from_str(json).unwrap();
    let seeds: BTreeSet<u64> = cases.iter().map(|c| c.seed).collect();
    assert_eq!(seeds.len(), cases.len());
    cases.iter().for_each(replay);
    cases.iter().map(|c| c.hashes.len()).sum()
}

#[test]
fn random_blocks_give_the_hashes_and_records_of_the_go_store() {
    assert!(replay_all(include_str!("../testdata/blocks.json")) >= 100);
}

/// The same for a larger file from `blocks.go`, which is not checked in.
#[test]
#[ignore = "needs a file from testdata/blocks.go in NIBIRU_GO_BLOCKS"]
fn many_random_blocks_match_the_go_store() {
    let Some(path) = std::env::var_os("NIBIRU_GO_BLOCKS") else {
        return;
    };
    let blocks = replay_all(&std::fs::read_to_string(path).unwrap());
    println!("{blocks} blocks match the Go store");
}
