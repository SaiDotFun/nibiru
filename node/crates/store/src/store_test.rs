use std::io::{BufRead, BufReader};
use std::process::{Command, Stdio};

use nibiru_node_types::MemStore;

use super::*;
use crate::store_key;
use crate::testdisk::Disk;
use crate::testutil::{assert_same, Rng};

// Names that are prefixes of each other and contain the escape byte.
const STORES: [&str; 4] = ["a", "a\0", "\u{1}", "never written"];
const MAX_KEY: usize = 7;

fn open_disk(disk: &Disk) -> FlatStore {
    let db = Database::builder()
        .set_cache_size(1 << 20)
        .create_with_backend(disk.clone())
        .unwrap();
    FlatStore::from_db(db, &STORES).unwrap()
}

fn random_batch(rng: &mut Rng) -> Batch {
    (0..rng.below(12))
        .map(|_| {
            let key = store_key(STORES[rng.below(3)], &rng.bytes(2));
            (key, (rng.below(3) > 0).then(|| rng.bytes(2)))
        })
        .collect()
}

fn hash_of(state: &MemStore) -> [u8; 32] {
    let mut sums: Summaries = STORES
        .iter()
        .map(|s| (s.to_string(), Summary::default()))
        .collect();
    for (state_key, value) in &state.0 {
        let (store, key) = split_store_key(state_key).unwrap();
        sums.get_mut(&store).unwrap().add(&store, key, value);
    }
    app_hash(&checksums(&sums))
}

/// The expected state at every readable height.
type Model = BTreeMap<u64, MemStore>;

fn next_state(model: &Model, batch: &Batch) -> MemStore {
    let mut state = model.values().last().cloned().unwrap_or_default();
    crate::apply(batch.clone(), &mut state).unwrap();
    state
}

fn assert_matches(store: &FlatStore, model: &Model, rng: &mut Rng) {
    let (tip, state) = model.last_key_value().unwrap();
    assert_eq!(store.height(), *tip);
    assert_eq!(store.app_hash(), hash_of(state));
    store.verify().unwrap();
    let keys: std::collections::BTreeSet<_> =
        model.values().flat_map(|s| s.0.keys()).collect();
    for (height, state) in model {
        let view = store.at(*height).unwrap();
        assert_same(&view, state, rng, MAX_KEY);
        for key in &keys {
            assert_eq!(view.get(key).unwrap(), state.get(key).unwrap());
        }
    }
    let oldest = *model.first_key_value().unwrap().0;
    assert_eq!(store.oldest().unwrap(), oldest);
    assert!(matches!(store.at(oldest - 1), Err(Error::Pruned(_))));
    assert!(matches!(store.at(tip + 1), Err(Error::Invalid(_))));
}

#[test]
fn random_blocks_match_a_model_across_reopen_and_pruning() {
    for seed in 0..40 {
        let rng = &mut Rng(seed);
        let disk = Disk::default();
        let mut store = open_disk(&disk);
        let mut model = Model::new();
        let first = 1 + rng.below(300) as u64;
        for height in first..first + 14 {
            let batch = random_batch(rng);
            let state = next_state(&model, &batch);
            // Asking for the hash first, even twice, changes nothing.
            for _ in 0..rng.below(3) {
                assert_eq!(
                    store.next_app_hash(height, &batch).unwrap(),
                    hash_of(&state)
                );
            }
            assert_eq!(store.commit(height, batch).unwrap(), hash_of(&state));
            model.insert(height, state);
            match rng.below(5) {
                0 => {
                    drop(store);
                    store = open_disk(&disk);
                }
                1 => {
                    let cutoff =
                        first + rng.below((height - first + 1) as usize) as u64;
                    while !store.prune(cutoff, 1 + rng.below(4)).unwrap() {}
                    model = model.split_off(&cutoff);
                }
                _ => {}
            }
        }
        assert_matches(&store, &model, rng);
    }
}

#[test]
fn a_full_prune_leaves_only_live_records() {
    let rng = &mut Rng(1);
    let store = open_disk(&Disk::default());
    for height in 1..30 {
        store.commit(height, random_batch(rng)).unwrap();
    }
    let hash = store.app_hash();
    assert!(store.prune(29, usize::MAX).unwrap());
    assert_eq!(store.app_hash(), hash);
    let table = store.latest().unwrap().table;
    let left = table
        .range(&[key::HISTORY][..]..&[key::CHANGED + 1][..])
        .unwrap()
        .count();
    assert_eq!(left, 0);
    // A lower cutoff later does not reopen pruned heights.
    store.prune(5, 1).unwrap();
    assert_eq!(store.oldest().unwrap(), 29);
    let infos = keys(&table, &commit_key(0), &commit_key(30), usize::MAX);
    assert_eq!(infos.unwrap(), [commit_key(29)]);
}

#[test]
fn power_loss_at_any_operation_keeps_a_whole_height() {
    let mut outcomes = [0; 2];
    for seed in 0..150 {
        let rng = &mut Rng(1000 + seed);
        let mut disk = Disk::default();
        let mut store = open_disk(&disk);
        let mut model = Model::new();
        for height in 1..4 {
            let batch = random_batch(rng);
            model.insert(height, next_state(&model, &batch));
            store.commit(height, batch).unwrap();
        }
        for _ in 0..3 {
            let height = store.height() + 1;
            let batch = random_batch(rng);
            let state = next_state(&model, &batch);
            disk.fail_after(rng.below(25));
            let result = store.commit(height, batch);
            assert_eq!(store.height(), height - u64::from(result.is_err()));

            let after = disk.after_power_loss(rng);
            drop(store);
            store = open_disk(&after);
            disk = after;
            // A failed commit may still have reached the disk, whole.
            if store.height() == height {
                model.insert(height, state);
            } else {
                assert!(
                    result.is_err(),
                    "seed {seed}: lost an acknowledged commit"
                );
            }
            outcomes[usize::from(store.height() == height)] += 1;
            assert_matches(&store, &model, rng);
        }
    }
    assert!(
        outcomes.iter().all(|n| *n > 20),
        "one-sided test: {outcomes:?}"
    );
}

thread_local! {
    /// Makes `commit` on this thread return before anything is synced.
    pub static UNSYNCED: std::cell::Cell<bool> = const { std::cell::Cell::new(false) };
}

/// Makes every earlier unsynced commit durable, with an empty commit.
fn sync(store: &FlatStore) -> Result<()> {
    let mut txn = store.db.begin_write().map_err(db_err)?;
    txn.set_two_phase_commit(true);
    txn.commit().map_err(db_err)
}

/// Each block commits unsynced, prunes, and is synced by an empty commit after
/// it. Power is cut at every disk operation in turn. The store must open whole
/// at the last block or the one before, and running the lost blocks again must
/// give the same hashes.
#[test]
fn an_unsynced_commit_is_kept_or_lost_whole() {
    const FIRST: u64 = 4;
    const LAST: u64 = 7;
    UNSYNCED.set(true);
    let mut kept = 0;
    let mut lost = 0;
    for seed in 0..6 {
        let rng = &mut Rng(5000 + seed);
        let base = Disk::default();
        let mut model = Model::new();
        let mut batches = BTreeMap::new();
        let store = open_disk(&base);
        for height in 1..=LAST {
            let batch = random_batch(rng);
            model.insert(height, next_state(&model, &batch));
            if height < FIRST {
                store.commit(height, batch).unwrap();
                sync(&store).unwrap();
            } else {
                batches.insert(height, batch);
            }
        }
        drop(store);

        for cut in 0.. {
            // Everything on `base` is synced, so this is a plain copy.
            let disk = base.after_power_loss(rng);
            let store = open_disk(&disk);
            disk.fail_after(cut);
            let (mut applied, mut durable) = (FIRST - 1, FIRST - 1);
            let result = (|| {
                for (height, batch) in &batches {
                    store.commit(*height, batch.clone())?;
                    applied = *height;
                    // Only as far as what is on disk.
                    store.prune(durable - 1, usize::MAX)?;
                    sync(&store)?;
                    durable = applied;
                }
                Ok::<_, Error>(())
            })();
            assert_eq!(store.height(), applied);
            assert!(applied - durable <= 1);

            for _ in 0..3 {
                let after = disk.after_power_loss(rng);
                let reopened = open_disk(&after);
                let height = reopened.height();
                assert!(
                    height == applied || height == durable,
                    "seed {seed}, cut {cut}: opened at {height}, applied {applied}, \
                     durable {durable}"
                );
                if applied > durable {
                    *(if height == applied {
                        &mut kept
                    } else {
                        &mut lost
                    }) += 1;
                }
                // Pruning belongs to the block it followed: both or neither.
                let mut expected = model.clone();
                expected.split_off(&(height + 1));
                if height >= FIRST {
                    expected = expected.split_off(&(height - 2));
                }
                assert_matches(&reopened, &expected, rng);

                for (height, batch) in batches.range(height + 1..) {
                    let hash = reopened.commit(*height, batch.clone()).unwrap();
                    assert_eq!(hash, hash_of(&model[height]));
                }
                reopened.verify().unwrap();
            }
            if result.is_ok() {
                assert!(cut > 20, "only {cut} disk operations");
                break;
            }
        }
    }
    UNSYNCED.set(false);
    assert!(
        kept > 5 && lost > 100,
        "one-sided test: kept {kept}, lost {lost}"
    );
}

/// The batch that both the killed process and its parent derive from a height.
fn numbered_batch(height: u64) -> Batch {
    let rng = &mut Rng(height);
    (0..200)
        .map(|_| {
            let key = store_key("a", &(rng.below(500) as u32).to_be_bytes());
            (key, (rng.below(4) > 0).then(|| vec![height as u8; 100]))
        })
        .collect()
}

const CRASH_PATH: &str = "NIBIRU_STORE_CRASH_TEST_PATH";

#[test]
#[ignore = "started and killed by a_killed_process_keeps_every_acknowledged_height"]
fn crash_child() {
    let Some(path) = std::env::var_os(CRASH_PATH) else {
        return;
    };
    let store = FlatStore::open(path, &STORES).unwrap();
    for height in store.height() + 1.. {
        store.commit(height, numbered_batch(height)).unwrap();
        println!("\ncommitted {height}");
    }
}

#[test]
fn a_killed_process_keeps_every_acknowledged_height() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("state.redb");
    let rng = &mut Rng(7);
    let mut model = MemStore::default();
    let mut height = 0;
    for _ in 0..5 {
        let mut child = Command::new(std::env::current_exe().unwrap())
            .args([
                "store::tests::crash_child",
                "--exact",
                "--ignored",
                "--nocapture",
            ])
            .env(CRASH_PATH, &path)
            .stdout(Stdio::piped())
            .spawn()
            .unwrap();
        let out = BufReader::new(child.stdout.take().unwrap());
        let acked = out
            .lines()
            .filter_map(|l| {
                l.unwrap().strip_prefix("committed ")?.parse::<u64>().ok()
            })
            .nth(3 + rng.below(10))
            .unwrap();
        std::thread::sleep(std::time::Duration::from_micros(
            rng.below(5000) as u64
        ));
        child.kill().unwrap();
        child.wait().unwrap();

        let store = FlatStore::open(&path, &STORES).unwrap();
        assert!(store.height() >= acked);
        for h in height + 1..=store.height() {
            crate::apply(numbered_batch(h), &mut model).unwrap();
        }
        height = store.height();
        assert_eq!(store.app_hash(), hash_of(&model));
        store.verify().unwrap();
    }
}

#[test]
fn a_view_is_not_affected_by_later_commits_or_pruning() {
    let rng = &mut Rng(3);
    let store = open_disk(&Disk::default());
    let mut model = Model::new();
    let mut views = vec![];
    for height in 1..20 {
        let batch = random_batch(rng);
        model.insert(height, next_state(&model, &batch));
        store.commit(height, batch).unwrap();
        views.push((height, store.latest().unwrap()));
        views.push((height / 2 + 1, store.at(height / 2 + 1).unwrap()));
    }
    store.prune(19, usize::MAX).unwrap();
    store.commit(20, random_batch(rng)).unwrap();
    for (height, view) in views {
        assert_eq!(view.height(), height);
        assert_same(&view, &model[&height], rng, MAX_KEY);
    }
}

/// Every record in the database, including history and metadata.
fn dump(store: &FlatStore) -> Vec<(Vec<u8>, Vec<u8>)> {
    let table = store.latest().unwrap().table;
    let records = table.range(..).unwrap();
    records
        .map(|r| {
            r.map(|(k, v)| (k.value().to_vec(), v.value().to_vec()))
                .unwrap()
        })
        .collect()
}

#[test]
fn asking_for_the_next_app_hash_changes_nothing() {
    let store = open_disk(&Disk::default());
    let set = |key: Vec<u8>| Batch::from([(key, Some(b"v".to_vec()))]);
    let good = set(store_key("a", b"k"));
    let unmounted = set(store_key("unknown", b"k"));
    // `next` is the first height for the empty store, then the one after 5.
    for next in [5, 6] {
        let state = |s: &FlatStore| (s.height(), s.app_hash(), dump(s));
        let before = state(&store);
        let hash = store.next_app_hash(next, &good).unwrap();
        assert_eq!(store.next_app_hash(next, &good).unwrap(), hash);
        assert!(store.next_app_hash(next, &unmounted).is_err());
        assert!(store.next_app_hash(0, &good).is_err());
        if next == 6 {
            assert!(store.next_app_hash(5, &good).is_err());
            assert!(store.next_app_hash(7, &good).is_err());
        }
        assert_eq!(state(&store), before);
        // Another block may be committed than the one asked about.
        let other = set(store_key("a", &[next as u8]));
        let want = store.next_app_hash(next, &other).unwrap();
        assert_eq!(store.commit(next, other).unwrap(), want);
        assert_ne!(want, hash);
    }
}

#[test]
fn invalid_commits_change_nothing() {
    let store = open_disk(&Disk::default());
    let set = |key: Vec<u8>| Batch::from([(key, Some(b"v".to_vec()))]);
    assert!(store.commit(0, Batch::new()).is_err());
    store.commit(5, set(store_key("a", b"k"))).unwrap();
    let hash = store.app_hash();
    for height in [4, 5, 7] {
        assert!(store.commit(height, Batch::new()).is_err());
    }
    let mut mixed = set(store_key("a", b"k2"));
    mixed.extend(set(store_key("unknown", b"k")));
    assert!(store.commit(6, mixed).is_err());
    assert!(store.commit(6, set(b"no store".to_vec())).is_err());
    assert_eq!((store.height(), store.app_hash()), (5, hash));
    assert_eq!(
        store.latest().unwrap().get(&store_key("a", b"k2")).unwrap(),
        None
    );
    // Neither a transient write nor a rewrite of the same value is a change.
    let mut nothing = set(store_key("transient_params", b"k"));
    nothing.extend(set(store_key("a", b"k")));
    store.commit(6, nothing).unwrap();
    assert_eq!(store.app_hash(), hash);
    let view = store.latest().unwrap();
    assert_eq!(view.range(None, None, false).unwrap().count(), 1);
    let changed = view
        .table
        .range(&[key::HISTORY][..]..&[key::CHANGED + 1][..]);
    assert_eq!(changed.unwrap().count(), 0);
}

#[test]
fn opening_checks_the_store_list_and_the_summaries() {
    let disk = Disk::default();
    let mut batch = Batch::new();
    batch.insert(store_key("a", b"k"), Some(b"v".to_vec()));
    open_disk(&disk).commit(1, batch).unwrap();
    let db = || {
        Database::builder()
            .create_with_backend(disk.clone())
            .unwrap()
    };
    for stores in [
        &["a"][..],
        &["a", "b"],
        &[],
        &["a", "a"],
        &["a", ""],
        &["transient_a"],
    ] {
        assert!(matches!(
            FlatStore::from_db(db(), stores),
            Err(Error::Invalid(_))
        ));
    }

    let edit = |key: &[u8], value: &[u8]| {
        let db = db();
        let txn = db.begin_write().unwrap();
        put(&mut txn.open_table(TABLE).unwrap(), key, value).unwrap();
        txn.commit().unwrap();
    };
    edit(&live_key(&store_key("a", b"k")), b"changed");
    assert!(matches!(open_disk(&disk).verify(), Err(Error::Store(_))));
    edit(&summary_key("a"), &[0; 2048]);
    assert!(matches!(
        FlatStore::from_db(db(), &STORES),
        Err(Error::Store(_))
    ));
}

#[test]
fn physical_keys_match_the_go_layout() {
    // From LiveKey, HistoryKey, ChangedKey, SummaryKey and MetaKey in flat.go.
    let state_key = store_key("a\0", b"k\0");
    assert_eq!(live_key(&state_key), b"\x01a\0\xff\0\x01k\0");
    let history = [
        &history_prefix(&state_key).unwrap()[..],
        &7u64.to_be_bytes(),
    ]
    .concat();
    assert_eq!(history, b"\x02a\0\xff\0\x01k\0\xff\0\x01\0\0\0\0\0\0\0\x07");
    assert_eq!(
        key::split_history_key(&history).unwrap(),
        (state_key.clone(), 7)
    );
    assert_eq!(
        changed_key(7, &state_key),
        b"\x03\0\0\0\0\0\0\0\x07a\0\xff\0\x01k\0"
    );
    assert_eq!(summary_key("bank"), b"\x04bank");
    assert_eq!(meta_key(LATEST), b"\x05commit/latest");
}

#[test]
fn commit_info_matches_the_go_encoding() {
    let vectors: serde_json::Value = serde_json::from_str(include_str!(
        "../../commitment/testdata/app_hash.json"
    ))
    .unwrap();
    for v in vectors.as_array().unwrap() {
        let bytes = hex::decode(v["commit_info"].as_str().unwrap()).unwrap();
        let mut got = CommitInfo::decode(&bytes[..]).unwrap();
        got.store_infos.sort_by(|a, b| a.name.cmp(&b.name));
        let sums = v["stores"]
            .as_array()
            .unwrap()
            .iter()
            .map(|s| {
                let sum = hex::decode(s["checksum"].as_str().unwrap()).unwrap();
                (
                    s["name"].as_str().unwrap().to_string(),
                    sum.try_into().unwrap(),
                )
            })
            .collect();
        assert_eq!(got, CommitInfo::new(300, &sums));
        // Go also writes a timestamp, which comes last.
        assert!(bytes.len() > got.encoded_len());
    }
}

#[test]
fn an_upgrade_adds_and_removes_stores_at_its_first_commit() {
    let disk = Disk::default();
    let db = || {
        Database::builder()
            .create_with_backend(disk.clone())
            .unwrap()
    };
    let set = |store: &str| (store_key(store, b"k"), Some(b"v".to_vec()));
    let old = FlatStore::from_db(db(), &["bank", "ibc"]).unwrap();
    old.commit(1, Batch::from([set("bank"), set("ibc")]))
        .unwrap();
    let hash = old.app_hash();
    drop(old);

    let new = ["bank", "sudo"];
    assert!(FlatStore::from_db(db(), &new).is_err());
    // A crash before the commit changes nothing, so it can be opened again.
    for _ in 0..2 {
        let store = FlatStore::upgrade_db(db(), &new).unwrap();
        assert_eq!((store.height(), store.app_hash()), (1, hash));
    }
    let store = FlatStore::upgrade_db(db(), &new).unwrap();
    assert!(store.next_app_hash(2, &Batch::from([set("ibc")])).is_err());
    assert!(store.commit(2, Batch::from([set("ibc")])).is_err());
    // Deleting a record of the removed store is allowed and makes no difference.
    let block = Batch::from([set("sudo"), (store_key("ibc", b"k"), None)]);
    let next = store.next_app_hash(2, &block).unwrap();
    assert_eq!(
        next,
        store.next_app_hash(2, &Batch::from([set("sudo")])).unwrap()
    );
    assert_eq!((store.height(), store.app_hash()), (1, hash));
    let hash = store.commit(2, block).unwrap();
    assert_eq!(hash, next);

    // The result is that of a store that never had the removed one.
    let fresh = FlatStore::from_db(
        Database::builder()
            .create_with_backend(Disk::default())
            .unwrap(),
        &new,
    )
    .unwrap();
    assert_eq!(
        fresh
            .commit(2, Batch::from([set("bank"), set("sudo")]))
            .unwrap(),
        hash
    );
    store.verify().unwrap();
    let ibc = store_key("ibc", b"k");
    assert_eq!(store.latest().unwrap().get(&ibc).unwrap(), None);
    assert_eq!(store.at(1).unwrap().get(&ibc).unwrap(), Some(b"v".to_vec()));
    let table = store.latest().unwrap().table;
    assert!(table.get(&summary_key("ibc")[..]).unwrap().is_none());

    drop((table, store));
    assert_eq!(FlatStore::from_db(db(), &new).unwrap().app_hash(), hash);
    assert_eq!(FlatStore::upgrade_db(db(), &new).unwrap().app_hash(), hash);
}
