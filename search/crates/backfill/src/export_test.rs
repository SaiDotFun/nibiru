use super::*;
use nibiru_search_codec::encode_block;
use nibiru_search_types::{Attribute, Event, TxRecord};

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

#[test]
fn reads_what_the_go_exporter_wrote() {
    let mut export = Export::new(std::io::sink(), VECTORS).unwrap();
    assert_eq!(export.latest().unwrap(), 3);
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
    let mut export = Export::new(std::io::sink(), VECTORS).unwrap();
    let mut out = [&b"L"[..], &8u32.to_be_bytes(), &3u64.to_be_bytes()].concat();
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
        let result = Export::new(std::io::sink(), &VECTORS[..end])
            .and_then(|mut e| Ok((e.fetch(1, 3)?, e.fetch(2, 1)?)));
        assert!(matches!(result, Err(Error::Source(_))), "{end}");
    }
}

#[test]
fn a_failed_answer_leaves_the_next_one_readable() {
    let start = 13;
    let answers = [
        &VECTORS[..start],
        b"B\0\0\0\x02\x01\x01",
        &VECTORS[start..start + 5 + VECTORS[start + 4] as usize],
        b".\0\0\0\0",
        b"E\0\0\0\x04gone",
        &VECTORS[start..],
    ]
    .concat();
    let mut export =
        Export::new(std::io::sink(), std::io::Cursor::new(answers)).unwrap();
    assert!(matches!(export.fetch(1, 2), Err(Error::Storage(_))));
    assert!(matches!(export.fetch(1, 2), Err(Error::Source(e)) if e == "gone"));
    assert_eq!(export.fetch(1, 3).unwrap().len(), 3);
    assert!(matches!(export.fetch(4, 1), Err(Error::Source(_))));
}
