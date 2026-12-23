use super::*;
use nibiru_search_types::{Attribute, BlockRecord};

/// A block whose begin block has `events` events of type `tick`.
fn block(height: u64, events: u32) -> BlockRecord {
    let attribute = |key: &str, value: String| Attribute {
        key: key.into(),
        value,
        index: true,
    };
    BlockRecord {
        chain_id: "test-1".into(),
        height,
        time_unix_nanos: 0,
        hash: [height as u8; 32],
        parent_hash: [height as u8 - 1; 32],
        txs: vec![],
        block_events: (0..events)
            .map(|n| Event {
                kind: "tick".into(),
                attributes: vec![
                    attribute("n", n.to_string()),
                    attribute("mode", "BeginBlock".into()),
                ],
            })
            .collect(),
    }
}

fn store(
    heights: impl IntoIterator<Item = u64>,
) -> (tempfile::TempDir, Store<impl Engine>) {
    let dir = tempfile::tempdir().unwrap();
    let store = Store::open_fjall(dir.path().join("index"), 1 << 20).unwrap();
    for height in heights {
        store.append(&[block(height, 2)]).unwrap();
    }
    (dir, store)
}

fn ticks() -> EventFilter {
    EventFilter {
        kind: "tick".into(),
        ..EventFilter::default()
    }
}

fn search<E: Engine>(
    store: &Store<E>,
    filter: &EventFilter,
    cursor: &str,
    limit: i64,
) -> Result<EventPage> {
    event_search(store, filter, cursor, limit, &|| Ok(()))
}

fn heights(page: &EventPage) -> Vec<u64> {
    page.events.iter().map(|e| e.place.height).collect()
}

/// The layout of `encodeCursor` in `bft/state/eventsearch/search.go`.
#[test]
fn a_cursor_has_the_bytes_of_the_go_node() {
    let after = Place {
        height: 0x0203,
        phase: TX,
        tx: 4,
        event: 5,
    };
    let cursor = Cursor {
        head: 0x0607,
        after,
        filter: [8; 32],
        coverage: [9; 32],
    };
    let mut want = vec![
        1, 0, 0, 0, 0, 0, 0, 6, 7, 0, 0, 0, 0, 0, 0, 2, 3, 1, 0, 0, 0, 4, 0, 0,
        0, 5,
    ];
    want.extend([8; 32]);
    want.extend([9; 32]);
    let text = cursor.encode();
    assert_eq!(BASE64_URL_SAFE_NO_PAD.decode(&text).unwrap(), want);
    let back = Cursor::decode(&text).unwrap();
    assert_eq!((back.head, back.after), (cursor.head, cursor.after));
    assert_eq!(
        (back.filter, back.coverage),
        (cursor.filter, cursor.coverage)
    );
}

#[test]
fn damaged_cursors_are_refused() {
    let (_dir, store) = store(1..=3);
    let good = search(&store, &ticks(), "", 1).unwrap().next_cursor;
    let bytes = BASE64_URL_SAFE_NO_PAD.decode(&good).unwrap();
    let changed = |at: usize, value: u8| {
        let mut bytes = bytes.clone();
        bytes[at] = value;
        BASE64_URL_SAFE_NO_PAD.encode(bytes)
    };
    let mut bad: Vec<String> =
        (1..good.len()).map(|n| good[..n].into()).collect();
    bad.extend([
        format!("{good}A"),
        format!("{good}="),
        good.replacen('A', "+", 1),
        "é".into(),
    ]);
    // Another version, no head and a head above the largest height.
    bad.extend([changed(0, 2), changed(8, 0), changed(1, 0x80)]);
    // A head above the index, and a position outside the searched heights.
    bad.extend([changed(8, 200), changed(16, 0), changed(16, 200)]);
    // Another filter or coverage.
    bad.extend([changed(26, bytes[26] ^ 1), changed(58, bytes[58] ^ 1)]);
    for cursor in bad {
        let got = search(&store, &ticks(), &cursor, 1);
        assert!(matches!(got, Err(Error::Query(_))), "{cursor}: {got:?}");
    }
    assert!(search(&store, &ticks(), &good, 1).is_ok());
}

#[test]
fn a_cursor_belongs_to_one_filter() {
    let (_dir, store) = store(1..=3);
    let cursor = search(&store, &ticks(), "", 1).unwrap().next_cursor;
    let mut other = ticks();
    other.max_height = 3;
    let error = search(&store, &other, &cursor, 1).unwrap_err().to_string();
    assert!(
        error.contains("event search cursor does not match the query"),
        "{error}"
    );
    // The limit may change between pages.
    let rest = search(&store, &ticks(), &cursor, 200).unwrap();
    assert_eq!(
        (heights(&rest), &rest.next_cursor[..]),
        (vec![1, 2, 2, 3, 3], "")
    );
}

#[test]
fn new_blocks_do_not_change_a_started_search() {
    let (_dir, store) = store(1..=3);
    let first = search(&store, &ticks(), "", 1).unwrap();
    store.append(&[block(4, 2)]).unwrap();
    let rest = search(&store, &ticks(), &first.next_cursor, 200).unwrap();
    assert_eq!(heights(&rest), [1, 2, 2, 3, 3]);
    assert_eq!(rest.coverage, [HeightRange(1, 3)]);
}

#[test]
fn history_that_arrives_ends_a_started_search() {
    let (_dir, store) = store([1, 2, 5, 6]);
    let first = search(&store, &ticks(), "", 1).unwrap();
    assert_eq!(first.coverage, [HeightRange(1, 2), HeightRange(5, 6)]);
    // A gap between the ranges does not stop the pages.
    let rest = search(&store, &ticks(), &first.next_cursor, 200).unwrap();
    assert_eq!(heights(&rest), [1, 2, 2, 5, 5, 6, 6]);

    store.append(&[block(3, 2)]).unwrap();
    let error = search(&store, &ticks(), &first.next_cursor, 1)
        .unwrap_err()
        .to_string();
    assert!(
        error.contains("event index coverage changed; start a new search"),
        "{error}"
    );
}

#[test]
fn limits_and_filters_are_checked() {
    let (_dir, store) = store(1..=30);
    assert_eq!(search(&store, &ticks(), "", 0).unwrap().events.len(), 50);
    assert_eq!(search(&store, &ticks(), "", 200).unwrap().events.len(), 60);
    for limit in [-1, 201, i64::MIN] {
        assert!(
            matches!(search(&store, &ticks(), "", limit), Err(Error::Query(_))),
            "{limit}"
        );
    }
    let filter = |min_height, max_height, phase: &str| EventFilter {
        min_height,
        max_height,
        phases: vec![phase.into()],
        ..ticks()
    };
    for bad in [
        filter(-1, 0, "tx"),
        filter(0, -1, "tx"),
        filter(3, 2, "tx"),
        filter(0, 0, "x"),
    ] {
        assert!(
            matches!(search(&store, &bad, "", 1), Err(Error::Query(_))),
            "{bad:?}"
        );
    }
    assert!(search(&store, &filter(3, 0, "tx"), "", 1)
        .unwrap()
        .events
        .is_empty());
    assert_eq!(
        heights(&search(&store, &filter(30, 0, "begin_block"), "", 1).unwrap()),
        [30]
    );
}
