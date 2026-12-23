use super::*;
use nibiru_search_types::{Event, TxRecord};
use std::io::{BufRead, BufReader};
use std::os::unix::net::UnixListener;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::thread::JoinHandle;

const PATIENCE: Duration = Duration::from_millis(50);

fn hash(height: u64) -> [u8; 32] {
    [height as u8; 32]
}

fn block(height: u64) -> BlockRecord {
    BlockRecord {
        chain_id: "test-1".into(),
        height,
        time_unix_nanos: height as i64,
        hash: hash(height),
        parent_hash: hash(height - 1),
        txs: vec![TxRecord {
            index: 0,
            hash: [9; 32],
            bytes: vec![7; 100_000],
            code: 0,
            codespace: String::new(),
            data: vec![],
            log: String::new(),
            info: String::new(),
            gas_wanted: 2,
            gas_used: 1,
            events: vec![Event {
                kind: "t".into(),
                attributes: vec![],
            }],
        }],
        block_events: vec![],
    }
}

fn latest(height: u64) -> Vec<u8> {
    Frame::Latest(height).encode()
}

fn blocks(from: u64, to: u64) -> Vec<u8> {
    (from..=to)
        .flat_map(|h| Frame::Block(Box::new(block(h))).encode())
        .collect()
}

fn raw(kind: u8, payload: &[u8]) -> Vec<u8> {
    [&[kind], &(payload.len() as u32).to_be_bytes()[..], payload].concat()
}

fn expected(from: u64, to: u64) -> Vec<BlockRecord> {
    (from..=to).map(block).collect()
}

/// Runs one closure for each connection, in order.
fn node(
    sessions: Vec<Box<dyn FnOnce(UnixStream) + Send>>,
) -> (StreamSource, JoinHandle<()>) {
    static NEXT: AtomicUsize = AtomicUsize::new(0);
    let name = format!(
        "feed-{}-{}",
        std::process::id(),
        NEXT.fetch_add(1, Ordering::Relaxed)
    );
    let path = std::env::temp_dir().join(name);
    let listener = UnixListener::bind(&path).unwrap();
    let socket = path.clone();
    let server = std::thread::spawn(move || {
        for session in sessions {
            session(listener.accept().unwrap().0);
        }
        std::fs::remove_file(socket).unwrap();
    });
    (StreamSource::new(path, "test-1", PATIENCE), server)
}

fn hello(socket: &UnixStream) -> String {
    let mut line = String::new();
    BufReader::new(socket).read_line(&mut line).unwrap();
    line
}

fn send(mut socket: &UnixStream, bytes: &[u8]) {
    socket.write_all(bytes).unwrap();
}

#[test]
fn catches_up_then_waits_for_new_blocks() {
    let (mut source, server) = node(vec![Box::new(|s| {
        send(&s, &latest(12));
        assert_eq!(hello(&s), "test-1 9 -\n");
        send(&s, &blocks(10, 12));
        std::thread::sleep(PATIENCE * 3);
        // The announcement and the block can arrive apart, and in pieces.
        send(&s, &latest(13));
        let bytes = blocks(13, 13);
        for part in bytes.chunks(40_000) {
            std::thread::sleep(PATIENCE / 2);
            send(&s, part);
        }
        send(&s, &[latest(15), blocks(14, 15)].concat());
        assert_eq!(hello(&s), "", "the source stays connected until dropped");
    })]);
    assert_eq!(source.latest().unwrap(), 12);
    assert_eq!(source.fetch(10, 2).unwrap(), expected(10, 11));
    assert_eq!(source.latest().unwrap(), 12);
    assert_eq!(source.fetch(12, 100).unwrap(), expected(12, 12));
    assert_eq!(source.fetch(13, 100).unwrap(), []);
    while source.latest().unwrap() < 13 {}
    assert_eq!(source.fetch(13, 1).unwrap(), expected(13, 13));
    assert_eq!(source.fetch(14, 1).unwrap(), expected(14, 14));
    assert_eq!(source.fetch(15, 1).unwrap(), expected(15, 15));
    drop(source);
    server.join().unwrap();
}

#[test]
fn reconnects_from_the_last_block_it_returned() {
    let (mut source, server) = node(vec![
        Box::new(|s| {
            send(&s, &latest(9));
            hello(&s);
            // Killed in the middle of block 7.
            let bytes = blocks(5, 7);
            send(&s, &bytes[..bytes.len() - 10]);
        }),
        Box::new(|s| {
            send(&s, &latest(9));
            assert_eq!(
                hello(&s),
                format!("test-1 6 {}\n", hex::encode(hash(6)))
            );
            send(&s, &blocks(7, 9));
        }),
        // Another height than the next one also needs a new connection.
        Box::new(|s| {
            send(&s, &latest(9));
            assert_eq!(hello(&s), "test-1 2 -\n");
            send(&s, &blocks(3, 4));
        }),
    ]);
    assert_eq!(source.fetch(5, 5).unwrap(), expected(5, 6));
    assert_eq!(source.fetch(7, 3).unwrap(), expected(7, 9));
    assert_eq!(source.fetch(3, 2).unwrap(), expected(3, 4));
    drop(source);
    server.join().unwrap();
}

#[test]
fn reports_why_the_node_refused() {
    let refuse = |frame: Vec<u8>| -> Box<dyn FnOnce(UnixStream) + Send> {
        Box::new(move |s| {
            send(&s, &latest(50));
            hello(&s);
            send(&s, &frame);
        })
    };
    let (mut source, server) = node(vec![
        refuse(Frame::Pruned(20).encode()),
        refuse(Frame::Conflict(4).encode()),
        refuse(Frame::Failed("wrong chain".into()).encode()),
        refuse(raw(b'B', b"\x01garbage")),
        refuse(blocks(6, 6)),
        refuse(raw(b'L', b"short")),
        refuse(raw(b'?', b"")),
    ]);
    assert!(matches!(
        source.fetch(5, 1),
        Err(Error::NotCovered { from: 5, to: 19 })
    ));
    assert!(matches!(source.fetch(5, 1), Err(Error::Conflict(4))));
    for expected in [
        "wrong chain",
        "unreadable block",
        "sent block 6",
        "not 8 bytes",
        "unknown frame",
    ] {
        match source.fetch(5, 1) {
            Err(Error::Source(why)) => assert!(why.contains(expected), "{why}"),
            other => panic!("{expected}: {other:?}"),
        }
    }
    server.join().unwrap();
    assert!(
        matches!(source.fetch(5, 1), Err(Error::Source(_))),
        "the socket is gone"
    );
}

#[test]
fn rejects_a_block_that_does_not_follow_the_last_one() {
    let (mut source, server) = node(vec![Box::new(|s| {
        send(&s, &latest(6));
        hello(&s);
        let mut fork = block(6);
        fork.parent_hash = [1; 32];
        send(
            &s,
            &[blocks(5, 5), Frame::Block(Box::new(fork)).encode()].concat(),
        );
        let _ = hello(&s);
    })]);
    assert_eq!(source.fetch(5, 1).unwrap(), expected(5, 5));
    assert!(matches!(source.fetch(6, 1), Err(Error::Conflict(6))));
    drop(source);
    server.join().unwrap();
}

/// The bytes `bft/blockstream/session_test.go` recorded from the Go server.
#[test]
fn reads_what_the_go_server_sends() {
    const SESSION: &[u8] =
        include_bytes!("../../../../bft/blockstream/testdata/session.bin");
    let (mut source, server) = node(vec![Box::new(|s| {
        send(&s, SESSION);
        assert_eq!(hello(&s), "test-1 1 -\n");
        assert_eq!(hello(&s), "");
    })]);
    assert_eq!(source.latest().unwrap(), 3);
    let mut run = source.fetch(2, 2).unwrap();
    while source.latest().unwrap() < 4 {}
    run.extend(source.fetch(4, 1).unwrap());
    assert_eq!(run.iter().map(|b| b.height).collect::<Vec<_>>(), [2, 3, 4]);
    for block in &run {
        let text = format!("tx{}", block.height);
        assert_eq!(block.chain_id, "test-1");
        assert_eq!(block.txs.len(), 1);
        assert!(block.txs[0].bytes.starts_with(text.as_bytes()));
        assert_eq!(block.txs[0].hash, crate::hash::sha256(&block.txs[0].bytes));
        assert_eq!(block.txs[0].gas_used, block.height as i64);
    }
    // A Rust node sends the same bytes.
    let mut frames = run.into_iter().map(|b| Frame::Block(Box::new(b)).encode());
    let mut sent = latest(3);
    sent.extend(frames.by_ref().take(2).flatten());
    sent.extend(latest(4));
    sent.extend(frames.flatten());
    assert!(sent == SESSION);
    drop(source);
    server.join().unwrap();
}
