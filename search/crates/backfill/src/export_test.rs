use super::*;
use crate::backfill_test::{block, config, run_until, Source, Store};
use nibiru_search_codec::encode_block;
use nibiru_search_types::{Attribute, Event, TxRecord};
use std::io::BufRead;
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
use std::sync::Arc;

/// Written by `go test ./search/export -args -update`. It holds the answers to
/// the requests "1 3" and "2 2" for the blocks in `vectorBlocks`.
const VECTORS: &[u8] = include_bytes!("../../../export/testdata/blocks.bin");

fn attribute(key: &str, value: &str, index: bool) -> Attribute {
    Attribute {
        key: key.into(),
        value: value.into(),
        index,
    }
}

fn event(kind: &str, attributes: Vec<Attribute>) -> Event {
    Event {
        kind: kind.into(),
        attributes,
    }
}

fn tx(index: u32, hash: [u8; 32], bytes: &[u8]) -> TxRecord {
    TxRecord {
        index,
        hash,
        bytes: bytes.into(),
        code: 0,
        codespace: String::new(),
        data: vec![],
        log: String::new(),
        info: String::new(),
        gas_wanted: 0,
        gas_used: 0,
        events: vec![],
    }
}

/// Gives the same answers to any requests, again after each restart.
fn replay(frames: &'static [u8]) -> Result<Export> {
    Export::new(move || {
        Ok(Pipes {
            requests: Box::new(std::io::sink()),
            frames: Box::new(frames),
            _process: None,
        })
    })
}

/// An exporter for blocks `1..=latest` of the test chain that ends itself
/// instead of answering request number `dies_at`.
fn serve(latest: u64, dies_at: usize) -> Result<Pipes> {
    let (requests_out, requests) = std::io::pipe().unwrap();
    let (frames, mut out) = std::io::pipe().unwrap();
    std::thread::spawn(move || {
        let mut send = |kind: u8, payload: &[u8]| {
            let len = (payload.len() as u32).to_be_bytes();
            out.write_all(&[&[kind], &len[..], payload].concat())
        };
        send(b'L', &[1u64.to_be_bytes(), latest.to_be_bytes()].concat())
            .unwrap();
        for (i, line) in BufReader::new(requests_out).lines().enumerate() {
            let line = line.unwrap();
            let (from, to) = line.split_once(' ').unwrap();
            let (from, to): (u64, u64) =
                (from.parse().unwrap(), to.parse().unwrap());
            assert!(1 <= from && to <= latest);
            for height in from..=to {
                if i == dies_at && height == to {
                    return;
                }
                send(b'B', &encode_block(&block(0, height))).unwrap();
            }
            send(b'.', &[]).unwrap();
        }
    });
    Ok(Pipes {
        requests: Box::new(requests),
        frames: Box::new(frames),
        _process: None,
    })
}

#[test]
fn a_stopped_exporter_starts_again() {
    let starts = Arc::new(AtomicU64::new(0));
    let counted = starts.clone();
    let mut export = Export::new(move || {
        counted.fetch_add(1, Relaxed);
        serve(60, 2)
    })
    .unwrap();
    let head = AtomicU64::new(60);
    let (store, mut live) = (Store::default(), Source::new(&head));
    run_until(&store, &mut live, &mut export, 60, &config()).unwrap();
    store.assert_holds(1, 60);
    // Nine batches, two for each life.
    assert_eq!(starts.load(Relaxed), 5);
}

#[test]
fn an_exporter_that_never_answers_ends_the_backfill() {
    let starts = Arc::new(AtomicU64::new(0));
    let counted = starts.clone();
    let mut export = Export::new(move || {
        counted.fetch_add(1, Relaxed);
        serve(60, 0)
    })
    .unwrap();
    let head = AtomicU64::new(60);
    let (store, mut live) = (Store::default(), Source::new(&head));
    let ended = run_until(&store, &mut live, &mut export, 60, &config());
    assert!(matches!(ended, Err(Error::Storage(e)) if e.contains("gave up")));
    assert_eq!(starts.load(Relaxed), u64::from(MAX_FAILURES));
}

#[test]
fn heights_above_the_export_come_from_the_node() {
    let head = AtomicU64::new(60);
    // The export ends inside a batch, at the start of one, and below them all.
    for latest in [40, 42, 1] {
        let export = Export::new(move || serve(latest, 2)).unwrap();
        let node = Source::new(&head);
        let mut archive = ExportAndNode::new(export, node, 1).unwrap();
        let (store, mut live) = (Store::default(), Source::new(&head));
        run_until(&store, &mut live, &mut archive, 60, &config()).unwrap();
        store.assert_holds(1, 60);
        let served = &archive.node.served;
        assert!(served.iter().all(|height| *height > latest));
        assert!((latest + 1..60).all(|height| served.contains(&height)));
    }
}

#[test]
fn an_export_that_starts_too_high_is_refused() {
    let export = || replay(VECTORS).unwrap();
    let head = AtomicU64::new(60);
    assert!(ExportAndNode::new(export(), Source::new(&head), 1).is_ok());
    let mut pruned = export();
    pruned.base = 3;
    let refused = ExportAndNode::new(pruned, Source::new(&head), 2);
    assert!(matches!(refused, Err(Error::Source(e)) if e.contains("height 3")));
}

/// Runs a real process, so that ending and restarting one is covered too.
#[test]
fn a_process_that_exits_is_started_again() {
    let mut command = Command::new("sh");
    command.args(["-c", "printf 'L\\0\\0\\0\\20\\0\\0\\0\\0\\0\\0\\0\\1\\0\\0\\0\\0\\0\\0\\0\\3'"]);
    let mut export = Export::spawn(command).unwrap();
    assert_eq!(export.latest().unwrap(), 3);
    for _ in 1..MAX_FAILURES {
        assert!(matches!(export.fetch(1, 1), Err(Error::Source(_))));
    }
    assert!(matches!(export.fetch(1, 1), Err(Error::Storage(_))));
}

#[test]
fn reads_what_the_go_exporter_wrote() {
    let mut export = replay(VECTORS).unwrap();
    assert_eq!((export.base(), export.latest().unwrap()), (1, 3));
    let blocks = export.fetch(1, 100).unwrap();
    assert_eq!(export.fetch(2, 1).unwrap(), blocks[1..2]);

    for (i, block) in blocks.iter().enumerate() {
        assert_eq!(block.chain_id, "test-1");
        assert_eq!(block.height, i as u64 + 1);
        let time = 1_700_000_000_000_000_007 + 1_500_000_000 * block.height;
        assert_eq!(block.time_unix_nanos, time as i64);
        let parent = i.checked_sub(1).map_or([0; 32], |p| blocks[p].hash);
        assert_eq!(block.parent_hash, parent);
    }
    assert_ne!(blocks[0].hash, blocks[1].hash);
    assert!(blocks[0].txs.is_empty() && blocks[0].block_events.is_empty());

    assert_eq!(
        blocks[1].block_events,
        [event(
            "mint",
            vec![
                attribute("amount", "5unibi", true),
                attribute("note", "é", false)
            ]
        )]
    );
    let long = "x".repeat(200);
    let [one, two] = &blocks[1].txs[..] else {
        panic!()
    };
    // sha256 of "one"
    assert_eq!(one.hash[..4], [0x76, 0x92, 0xc3, 0xad]);
    assert_eq!(
        *one,
        TxRecord {
            data: vec![0, 255],
            info: "info".into(),
            gas_wanted: 200,
            gas_used: 100,
            events: vec![
                event(
                    "transfer",
                    vec![
                        attribute("sender", "alice", true),
                        attribute("recipient", "alice", true)
                    ]
                ),
                event("transfer", vec![]),
            ],
            ..tx(0, one.hash, b"one")
        }
    );
    assert_eq!(
        *two,
        TxRecord {
            code: 5,
            codespace: "sdk".into(),
            log: long.clone(),
            gas_wanted: -1,
            gas_used: 1 << 40,
            events: vec![event("long", vec![attribute(&long, &long, false)])],
            ..tx(1, two.hash, b"two")
        }
    );

    // The format of older releases. Go adds the mode attributes on load.
    let [three] = &blocks[2].txs[..] else {
        panic!()
    };
    assert_eq!(
        *three,
        TxRecord {
            log: "bad \u{fffd}\u{fffd} byte".into(),
            events: vec![event("wasm", vec![attribute("action", "swap", true)])],
            ..tx(0, three.hash, b"three")
        }
    );
    assert_eq!(
        blocks[2].block_events,
        [
            event(
                "begin",
                vec![
                    attribute("k", "v", true),
                    attribute("mode", "BeginBlock", false)
                ]
            ),
            event("end", vec![attribute("mode", "EndBlock", false)]),
        ]
    );
}

#[test]
fn rust_encodes_the_same_bytes_as_go() {
    let mut export = replay(VECTORS).unwrap();
    let mut out = [
        &b"L"[..],
        &16u32.to_be_bytes(),
        &[0; 7],
        &[1],
        &[0; 7],
        &[3],
    ]
    .concat();
    for (from, max) in [(1, 3), (2, 1)] {
        for block in export.fetch(from, max).unwrap() {
            let bytes = encode_block(&block);
            out.push(b'B');
            out.extend((bytes.len() as u32).to_be_bytes());
            out.extend(bytes);
        }
        out.extend(b".\0\0\0\0");
    }
    assert!(out == VECTORS);
}

#[test]
fn a_stopped_exporter_is_an_error_at_every_byte() {
    for end in 0..VECTORS.len() {
        let result = replay(&VECTORS[..end])
            .and_then(|mut e| Ok((e.fetch(1, 3)?, e.fetch(2, 1)?)));
        assert!(matches!(result, Err(Error::Source(_))), "{end}");
    }
}

#[test]
fn a_failed_answer_leaves_the_next_one_readable() {
    let start = 21;
    let answers = [
        &VECTORS[..start],
        b"B\0\0\0\x02\x01\x01",
        &VECTORS[start..start + 5 + VECTORS[start + 4] as usize],
        b".\0\0\0\0",
        b"E\0\0\0\x04gone",
        &VECTORS[start..],
    ]
    .concat();
    let mut export = replay(answers.leak()).unwrap();
    assert!(matches!(export.fetch(1, 2), Err(Error::Storage(_))));
    assert!(matches!(export.fetch(1, 2), Err(Error::Source(e)) if e == "gone"));
    assert_eq!(export.fetch(1, 3).unwrap().len(), 3);
    assert!(matches!(export.fetch(4, 1), Err(Error::Source(_))));
}
