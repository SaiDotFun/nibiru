use super::*;
use nibiru_node_store::{store_key, testdisk::Disk};
use nibiru_node_types::{Batch, KvRead};
use std::path::Path;
use std::sync::mpsc;
use std::time::{Duration, Instant};

fn open(dir: &Path) -> (Arc<FlatStore>, Arc<SnapshotAdapter>) {
    let store = FlatStore::open(dir.join("state"), &["bank", "empty"]).unwrap();
    (
        Arc::new(store),
        Arc::new(SnapshotAdapter::open(dir.join("snapshots")).unwrap()),
    )
}

/// A store at height 3 and a snapshot of it.
fn source(dir: &Path) -> (Arc<FlatStore>, Arc<SnapshotAdapter>, AbciSnapshot) {
    let (store, adapter) = open(dir);
    for height in 1..=3u8 {
        let batch: Batch = (0..50)
            .map(|i| (store_key("bank", &[i]), Some(vec![height; 40])))
            .collect();
        store.commit(height.into(), batch).unwrap();
    }
    adapter.create_in_background(&store, 2, |_| Ok(())).unwrap();
    let start = Instant::now();
    while adapter.list().snapshots.is_empty() {
        assert!(start.elapsed() < Duration::from_secs(20), "no snapshot");
        thread::sleep(Duration::from_millis(5));
    }
    let snapshot = adapter.list().snapshots.remove(0);
    assert_eq!((snapshot.height, snapshot.chunks), (3, 1));
    (store, adapter, snapshot)
}

fn offer(snapshot: &AbciSnapshot, hash: &[u8]) -> RequestOfferSnapshot {
    RequestOfferSnapshot {
        snapshot: Some(snapshot.clone()),
        app_hash: hash.to_vec().into(),
    }
}

fn chunk(
    from: &SnapshotAdapter,
    snapshot: &AbciSnapshot,
) -> RequestApplySnapshotChunk {
    let request = RequestLoadSnapshotChunk {
        height: snapshot.height,
        format: snapshot.format,
        chunk: 0,
    };
    let chunk = from.load_chunk(request).chunk;
    RequestApplySnapshotChunk {
        index: 0,
        chunk,
        sender: "peer".into(),
    }
}

#[test]
fn restores_after_a_bad_chunk_and_serves_the_snapshot_on() {
    let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
    let (source, served, snapshot) = source(a.path());
    let (target, receiver) = open(b.path());
    assert_eq!(
        receiver
            .offer(offer(&snapshot, &source.app_hash()), &target)
            .result(),
        Offered::Accept
    );

    let good = chunk(&served, &snapshot);
    let mut bad = good.clone();
    bad.chunk = [&good.chunk[..], b"x"].concat().into();
    let answer = receiver.apply_chunk(bad, &target, |_| Ok(()));
    assert_eq!(answer.result(), Applied::Retry);
    assert_eq!(
        (answer.refetch_chunks, answer.reject_senders),
        (vec![0], vec!["peer".into()])
    );
    assert_eq!(target.height(), 0);

    assert_eq!(
        receiver.apply_chunk(good, &target, |_| Ok(())).result(),
        Applied::Accept
    );
    assert_eq!((target.height(), target.app_hash()), (3, source.app_hash()));
    let value = target
        .latest()
        .unwrap()
        .get(&store_key("bank", &[7]))
        .unwrap();
    assert_eq!(value.unwrap(), [3; 40]);
    assert_eq!(receiver.list().snapshots, [snapshot]);
}

#[test]
fn a_snapshot_with_another_app_hash_is_rejected_and_the_next_one_works() {
    let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
    let (source, served, snapshot) = source(a.path());
    let (target, receiver) = open(b.path());
    for (hash, want, height) in [
        ([9; 32], Applied::RejectSnapshot, 0),
        (source.app_hash(), Applied::Accept, 3),
    ] {
        assert_eq!(
            receiver.offer(offer(&snapshot, &hash), &target).result(),
            Offered::Accept
        );
        let answer =
            receiver.apply_chunk(chunk(&served, &snapshot), &target, |_| Ok(()));
        assert_eq!((answer.result(), target.height()), (want, height));
    }
}

#[test]
fn a_snapshot_waits_until_its_block_is_on_disk() {
    let dir = tempfile::tempdir().unwrap();
    let disk = Disk::default();
    let store = disk.open(&["bank"]).unwrap().with_background_sync();
    let store = Arc::new(store);
    let adapter = SnapshotAdapter::open(dir.path().join("snapshots")).unwrap();
    let adapter = Arc::new(adapter);
    let batch = Batch::from([(store_key("bank", b"k"), Some(b"v".to_vec()))]);

    let held = disk.hold_syncs();
    store.commit(1, batch).unwrap();
    let (send, written) = mpsc::channel();
    let seen = store.clone();
    // The extensions come after the records and before the snapshot is listed.
    adapter
        .create_in_background(&store, 2, move |_| {
            send.send(seen.synced_height()).unwrap();
            Ok(())
        })
        .unwrap();
    let early = written.recv_timeout(Duration::from_millis(300));
    assert_eq!(early, Err(mpsc::RecvTimeoutError::Timeout));
    assert!(adapter.list().snapshots.is_empty());

    drop(held);
    assert_eq!(written.recv().unwrap(), 1);
    // The adapter's thread holds this until it has listed the snapshot.
    drop(adapter.creating.lock().unwrap());
    assert_eq!(adapter.list().snapshots[0].height, 1);
}

#[test]
fn bad_offers_get_the_answer_that_consensus_acts_on() {
    let (a, b) = (tempfile::tempdir().unwrap(), tempfile::tempdir().unwrap());
    let (source, served, snapshot) = source(a.path());
    let (target, receiver) = open(b.path());
    let hash = source.app_hash();
    let changed = |change: fn(&mut AbciSnapshot)| {
        let mut snapshot = snapshot.clone();
        change(&mut snapshot);
        offer(&snapshot, &hash)
    };
    for (request, want) in [
        (RequestOfferSnapshot::default(), Offered::Reject),
        (offer(&snapshot, b"short"), Offered::Reject),
        (
            changed(|s| s.metadata = b"\xff".to_vec().into()),
            Offered::Reject,
        ),
        (changed(|s| s.chunks = 2), Offered::Reject),
        (changed(|s| s.format = 3), Offered::RejectFormat),
    ] {
        assert_eq!(receiver.offer(request, &target).result(), want);
    }
    assert_eq!(
        served.offer(offer(&snapshot, &hash), &source).result(),
        Offered::Abort
    );
    // Nothing was accepted, so a chunk has nowhere to go.
    let answer =
        receiver.apply_chunk(chunk(&served, &snapshot), &target, |_| Ok(()));
    assert_eq!(answer.result(), Applied::Abort);

    let missing = RequestLoadSnapshotChunk {
        height: 3,
        format: snapshot.format,
        chunk: 1,
    };
    assert!(served.load_chunk(missing).chunk.is_empty());
}
