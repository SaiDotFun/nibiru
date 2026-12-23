use std::collections::BTreeMap;
use std::fs;
use std::io::Cursor;

use nibiru_node_types::{Batch, KvRead, StateStore};
use nibiru_std::proto::cosmos::base::snapshots::v1beta1 as pb;

use super::*;
use crate::testdisk::Disk;
use crate::testutil::{assert_same, Rng};
use crate::{store_key, FlatStore, Snapshots};

const GO: &[u8] = include_bytes!("../testdata/snapshot");
const GO_STORES: [&str; 4] = ["acc", "bank", "empty", "wasm"];
const GO_HEIGHT: u64 = 77;

fn open_disk(disk: &Disk, stores: &[&str]) -> FlatStore {
    let db = redb::Database::builder()
        .create_with_backend(disk.clone())
        .unwrap();
    FlatStore::from_db(db, stores).unwrap()
}

fn empty(stores: &[&str]) -> FlatStore {
    open_disk(&Disk::default(), stores)
}

fn go_app_hash() -> [u8; 32] {
    let hash = include_str!("../testdata/snapshot.hash").trim();
    hex::decode(hash).unwrap().try_into().unwrap()
}

/// A store with history, some large values, and an empty store.
fn sample() -> FlatStore {
    let rng = &mut Rng(9);
    let store = empty(&GO_STORES);
    for height in 1..6 {
        let batch: Batch = (0..400)
            .map(|_| {
                let name = ["acc", "bank", "wasm"][rng.below(3)];
                let value = (rng.below(4) > 0).then(|| rng.bytes(300));
                (store_key(name, &rng.bytes(4)), value)
            })
            .collect();
        store.commit(height, batch).unwrap();
    }
    store
}

type Out<'a> = &'a mut ItemWriter<crate::snapshot_dir::ChunkWriter>;

fn write_code(out: Out) -> Result<()> {
    out.write(Item::Extension(pb::SnapshotExtensionMeta {
        name: "wasm".into(),
        format: 1,
    }))?;
    for code in [&b"code one"[..], b"code two"] {
        let payload = code.to_vec().into();
        out.write(Item::ExtensionPayload(pb::SnapshotExtensionPayload {
            payload,
        }))?;
    }
    Ok(())
}

fn read_code<R: Read>(items: &mut ItemReader<R>) -> Result<()> {
    let Some(Item::Extension(meta)) = items.next_item()? else {
        panic!("no extension")
    };
    assert_eq!((&meta.name[..], meta.format), ("wasm", 1));
    assert_eq!(items.next_payload()?.unwrap(), b"code one");
    assert_eq!(items.next_payload()?.unwrap(), b"code two");
    assert_eq!(items.next_payload()?, None);
    Ok(())
}

fn assert_empty(store: &FlatStore) {
    assert_eq!(store.height(), 0);
    let view = store.latest().unwrap();
    assert_eq!(view.range(None, None, false).unwrap().count(), 0);
}

#[test]
fn restores_a_go_snapshot() {
    let store = empty(&GO_STORES);
    let mut items = ItemReader::new(GO);
    store
        .restore(GO_HEIGHT, go_app_hash(), &mut items, read_code)
        .unwrap();
    assert_eq!(
        (store.height(), store.app_hash()),
        (GO_HEIGHT, go_app_hash())
    );
    assert_eq!(store.oldest().unwrap(), GO_HEIGHT);
    store.verify().unwrap();
    let view = store.latest().unwrap();
    assert_eq!(view.range(None, None, false).unwrap().count(), 900);
    let value = view.get(&store_key("bank", &[0, 1, 1, 0])).unwrap();
    assert_eq!(value.unwrap(), b"bankbank"); // i = 257, 257 % 5 = 2
}

#[test]
fn a_snapshot_of_an_older_height_restores_and_both_nodes_continue_alike() {
    let dir = tempfile::tempdir().unwrap();
    let source = sample();
    let mut served = Snapshots::open(dir.path().join("a")).unwrap();
    served.chunk_size = 1000;
    let snapshot = served.create(&source.at(4).unwrap(), write_code).unwrap();
    assert!(snapshot.chunks > 3);
    assert_eq!(served.list().unwrap(), std::slice::from_ref(&snapshot));

    let received = Snapshots::open(dir.path().join("b")).unwrap();
    let mut restore = received.restore(snapshot.clone()).unwrap();
    for i in 0..snapshot.chunks {
        let chunk = served.load_chunk(4, FORMAT, i).unwrap().unwrap();
        assert!(restore.add_chunk(&[&chunk[..], b"x"].concat()).is_err());
        assert_eq!(restore.add_chunk(&chunk).unwrap(), i + 1 == snapshot.chunks);
    }
    assert_eq!(served.load_chunk(4, FORMAT, snapshot.chunks).unwrap(), None);

    // The trusted hash of height 4 comes from replaying the same blocks.
    let hash = app_hash_at(&source, 4);
    let target = empty(&GO_STORES);
    restore.finish(&target, hash, read_code).unwrap();
    assert_eq!((target.height(), target.app_hash()), (4, hash));
    let (got, want) = (target.latest().unwrap(), source.at(4).unwrap());
    assert_same(&got, &want, &mut Rng(1), 8);
    // The receiver can serve the snapshot on.
    assert_eq!(received.list().unwrap(), [snapshot]);

    let changes: Batch = source
        .latest()
        .unwrap()
        .range(None, None, false)
        .unwrap()
        .map(|r| r.map(|(k, v)| (k, Some(v))).unwrap())
        .chain(want.range(None, None, false).unwrap().filter_map(|r| {
            let key = r.unwrap().0;
            let gone = source.latest().unwrap().get(&key).unwrap().is_none();
            gone.then_some((key, None))
        }))
        .collect();
    assert_eq!(target.commit(5, changes).unwrap(), source.app_hash());
}

fn app_hash_at(store: &FlatStore, height: u64) -> [u8; 32] {
    let view = store.at(height).unwrap();
    let checksums: BTreeMap<_, _> = GO_STORES
        .iter()
        .map(|name| {
            let mut sum = nibiru_node_commitment::Summary::default();
            for r in Scoped::new(&view, name).range(None, None, false).unwrap() {
                let (key, value) = r.unwrap();
                sum.add(name, &key, &value);
            }
            (name.to_string(), sum.checksum())
        })
        .collect();
    nibiru_node_commitment::app_hash(&checksums)
}

#[test]
fn a_bad_snapshot_leaves_the_store_empty() {
    let store = empty(&GO_STORES);
    let restore = |bytes: &[u8], hash| {
        store.restore(GO_HEIGHT, hash, &mut ItemReader::new(bytes), read_code)
    };
    let hash = go_app_hash();
    assert!(matches!(restore(GO, [1; 32]), Err(Error::Invalid(_))));
    for len in [0, 1, GO.len() / 2, GO.len() - 1] {
        assert!(restore(&GO[..len], hash).is_err(), "cut to {len} bytes");
    }
    let mut flipped = GO.to_vec();
    flipped[GO.len() / 2] ^= 1;
    assert!(restore(&flipped, hash).is_err());

    let stream = |items: &[Item]| {
        let mut out = ItemWriter::new(Vec::new());
        items.iter().for_each(|i| out.write(i.clone()).unwrap());
        out.finish().unwrap()
    };
    let name =
        |name: &str| Item::Store(pb::SnapshotStoreItem { name: name.into() });
    let kv = |key: &'static [u8]| {
        Item::Kv(pb::SnapshotKvItem {
            key: key.into(),
            value: Default::default(),
        })
    };
    for items in [
        &[kv(b"a")][..],
        &[name("bank"), name("acc")],
        &[name("acc"), name("acc")],
        &[name("")],
        &[name("acc"), kv(b"b"), kv(b"a")],
        &[name("acc"), kv(b"a"), kv(b"a")],
        &[name("acc"), name("bank"), name("wasm")],
    ] {
        let result = restore(&stream(items), hash);
        assert!(
            matches!(result, Err(Error::Invalid(_))),
            "{items:?}: {result:?}"
        );
    }
    assert_empty(&store);

    // Extensions that fail, or leave items unread, stop the restore too.
    type Extensions = fn(&mut ItemReader<&[u8]>) -> Result<()>;
    let failing: [Extensions; 2] = [|_| Err(db_err("disk full")), |_| Ok(())];
    for extensions in failing {
        assert!(store
            .restore(GO_HEIGHT, hash, &mut ItemReader::new(GO), extensions)
            .is_err());
    }
    assert_empty(&store);
    restore_ok(&store);
    // State is never replaced.
    assert!(store
        .restore(GO_HEIGHT, hash, &mut ItemReader::new(GO), read_code)
        .is_err());
}

fn restore_ok(store: &FlatStore) {
    store
        .restore(
            GO_HEIGHT,
            go_app_hash(),
            &mut ItemReader::new(GO),
            read_code,
        )
        .unwrap();
}

#[test]
fn power_loss_during_a_restore_leaves_all_or_nothing() {
    let mut outcomes = [0; 2];
    for seed in 0..60 {
        let rng = &mut Rng(seed);
        let disk = Disk::default();
        let store = open_disk(&disk, &GO_STORES);
        disk.fail_after(rng.below(60));
        let result = store.restore(
            GO_HEIGHT,
            go_app_hash(),
            &mut ItemReader::new(GO),
            read_code,
        );
        let after = disk.after_power_loss(rng);
        let store = open_disk(&after, &GO_STORES);
        if store.height() == 0 {
            assert!(result.is_err());
            assert_empty(&store);
            restore_ok(&store);
        }
        assert_eq!(store.app_hash(), go_app_hash());
        store.verify().unwrap();
        outcomes[usize::from(result.is_ok())] += 1;
    }
    assert!(
        outcomes.iter().all(|n| *n > 5),
        "one-sided test: {outcomes:?}"
    );
}

/// Commits a block, and prunes all history, each time the export writes.
struct CommitOnWrite<'a> {
    store: &'a FlatStore,
    rng: Rng,
    out: Vec<u8>,
}

impl Write for CommitOnWrite<'_> {
    fn write(&mut self, data: &[u8]) -> std::io::Result<usize> {
        let keys: Vec<Vec<u8>> = self
            .store
            .latest()
            .unwrap()
            .range(None, None, false)
            .unwrap()
            .map(|r| r.unwrap().0)
            .collect();
        // Overwrites, deletions and creations across the whole key space.
        let mut batch: Batch = (0..300)
            .map(|i| {
                (
                    keys[self.rng.below(keys.len())].clone(),
                    (i % 3 > 0).then(|| vec![i as u8]),
                )
            })
            .collect();
        batch
            .extend((0..50).map(|_| {
                (store_key("bank", &self.rng.bytes(9)), Some(vec![9]))
            }));
        let height = self.store.height() + 1;
        self.store.commit(height, batch).unwrap();
        assert!(self.store.prune(height, usize::MAX).unwrap());
        self.out.extend(data);
        Ok(data.len())
    }

    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

#[test]
fn a_snapshot_stays_exact_while_blocks_commit_and_its_height_is_pruned() {
    let rng = &mut Rng(4);
    let store = empty(&GO_STORES);
    let first: Batch = (0..4000)
        .map(|_| {
            let name = ["acc", "bank", "wasm"][rng.below(3)];
            (store_key(name, &rng.bytes(12)), Some(rng.bytes(300)))
        })
        .collect();
    let hash = store.commit(1, first).unwrap();

    let view = store.latest().unwrap();
    let out = CommitOnWrite {
        store: &store,
        rng: Rng(5),
        out: Vec::new(),
    };
    let mut items = ItemWriter::new(out);
    export(&view, &mut items).unwrap();
    let during = store.height() - 1;
    assert!(during >= 3, "only {during} commits ran during the export");
    let bytes = items.finish().unwrap().out;
    assert!(matches!(store.at(1), Err(Error::Pruned(1))));

    let restored = empty(&GO_STORES);
    restored
        .restore(1, hash, &mut ItemReader::new(&bytes[..]), |_| Ok(()))
        .unwrap();
    assert_same(&restored.latest().unwrap(), &view, rng, 12);
    store.verify().unwrap();
}

#[test]
fn pruning_keeps_the_newest_snapshots() {
    let dir = tempfile::tempdir().unwrap();
    let source = sample();
    let snapshots = Snapshots::open(dir.path()).unwrap();
    for height in [2, 5, 3] {
        snapshots
            .create(&source.at(height).unwrap(), |_| Ok(()))
            .unwrap();
    }
    // A leftover of a crash is not a snapshot, nor is a folder without its
    // info file.
    fs::create_dir_all(dir.path().join("create.tmp")).unwrap();
    fs::create_dir_all(dir.path().join("1")).unwrap();
    let heights = || -> Vec<u64> {
        snapshots.list().unwrap().iter().map(|s| s.height).collect()
    };
    snapshots.prune(0).unwrap();
    assert_eq!(heights(), [5, 3, 2]);
    snapshots.prune(2).unwrap();
    assert_eq!(heights(), [5, 3]);
    // What `list` sees when it read the heights just before the prune.
    assert_eq!(snapshots.info(2).unwrap(), None);
    // A damaged snapshot is still an error.
    fs::write(dir.path().join("3/snapshot"), [0xff]).unwrap();
    assert!(snapshots.list().is_err());
}

#[test]
fn a_restore_succeeds_even_if_the_snapshot_cannot_be_kept() {
    let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
    let source = sample();
    let made = Snapshots::open(a.path()).unwrap();
    let snapshot = made.create(&source.latest().unwrap(), |_| Ok(())).unwrap();
    // A file where the snapshot's folder should go.
    fs::write(b.path().join(snapshot.height.to_string()), b"").unwrap();
    let mut restore = Snapshots::open(b.path())
        .unwrap()
        .restore(snapshot.clone())
        .unwrap();
    for i in 0..snapshot.chunks {
        let chunk = made.load_chunk(snapshot.height, snapshot.format, i);
        restore.add_chunk(&chunk.unwrap().unwrap()).unwrap();
    }
    let target = empty(&GO_STORES);
    restore
        .finish(&target, source.app_hash(), |_| Ok(()))
        .unwrap();
    assert_eq!(
        (target.height(), target.app_hash()),
        (snapshot.height, source.app_hash())
    );
}

/// Writes a snapshot for `testdata/snapshot.go read` when asked to.
#[test]
#[ignore = "writes a file for a manual check with Go"]
fn write_a_snapshot_for_go() {
    let Some(path) = std::env::var_os("NIBIRU_SNAPSHOT_FOR_GO") else {
        return;
    };
    let source = sample();
    let mut out = ItemWriter::new(Cursor::new(Vec::new()));
    export(&source.latest().unwrap(), &mut out).unwrap();
    fs::write(path, out.finish().unwrap().into_inner()).unwrap();
    println!("app hash {}", hex::encode(source.app_hash()));
}
