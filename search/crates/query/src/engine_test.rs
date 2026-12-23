use std::alloc::{GlobalAlloc, Layout, System};
use std::cell::Cell;
use std::collections::BTreeMap;
use std::sync::atomic::{AtomicUsize, Ordering::Relaxed};

use nibiru_search_types::{Attribute, BlockRecord, Event, SearchStore};

use super::*;
use crate::filter::{AttributeFilter, EventGroup};
use crate::mem::MemStore;
use crate::{EventsOf, PositionIter, ValueIter, MAX_SCAN_HEIGHTS};

/// Small deterministic generator (xorshift).
struct Rng(u64);

impl Rng {
    fn below(&mut self, n: usize) -> usize {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        (self.0 % n as u64) as usize
    }

    fn pick<T: Clone>(&mut self, items: &[T]) -> T {
        items[self.below(items.len())].clone()
    }

    fn chance(&mut self, percent: usize) -> bool {
        self.below(100) < percent
    }
}

/// Values with their number in tenths, written by hand so that the oracle does
/// not depend on the code under test: as an integer, as a decimal, and whether
/// the number is only visible after trimming spaces.
const VALUES: [(&str, Option<i64>, Option<i64>, bool); 11] = [
    ("0", Some(0), Some(0), false),
    ("3", Some(30), Some(30), false),
    ("12", Some(120), Some(120), false),
    ("-4", Some(-40), Some(-40), false),
    ("007", Some(70), Some(70), false),
    (" 3 ", Some(30), Some(30), true),
    ("1.5", None, Some(15), false),
    ("\"3\"", None, Some(30), false),
    ("12unibi", None, None, false),
    ("abc", None, None, false),
    ("", None, None, false),
];
/// Operands with their number in tenths and whether they have a fraction.
const NUMBERS: [(&str, i64, bool); 7] = [
    ("0", 0, false),
    ("3", 30, false),
    ("7", 70, false),
    ("12", 120, false),
    ("1.5", 15, true),
    ("3.0", 30, true),
    ("11.9", 119, true),
];
/// ("a", "b.k") and ("a.b", "k") are the same attribute.
const KINDS: [&str; 5] = ["a", "a.b", "m", "m", ""];
const KEYS: [&str; 4] = ["k", "b.k", "v", ""];
const TAGS: [&str; 6] = ["a.k", "a.b.k", "a.v", "m.k", "m.v", "none.k"];

fn events(rng: &mut Rng) -> Vec<Event> {
    let event = |rng: &mut Rng| Event {
        kind: rng.pick(&KINDS).into(),
        attributes: (0..rng.below(4))
            .map(|_| Attribute {
                key: rng.pick(&KEYS).into(),
                value: rng.pick(&VALUES).0.into(),
                index: rng.chance(85),
            })
            .collect(),
    };
    (0..rng.below(5)).map(|_| event(rng)).collect()
}

fn tx(index: u32, hash: [u8; 32], code: u32, events: Vec<Event>) -> TxRecord {
    let bytes = vec![index as u8];
    let (codespace, log, info) = Default::default();
    let (data, gas_wanted, gas_used) = Default::default();
    TxRecord {
        index,
        hash,
        bytes,
        code,
        codespace,
        data,
        log,
        info,
        gas_wanted,
        gas_used,
        events,
    }
}

fn block(
    height: u64,
    txs: Vec<TxRecord>,
    block_events: Vec<Event>,
) -> BlockRecord {
    let hash = |height: u64| {
        let mut hash = [0; 32];
        hash[..8].copy_from_slice(&height.to_be_bytes());
        hash
    };
    let (hash, parent_hash) = (hash(height), hash(height - 1));
    let chain_id = "test-1".into();
    BlockRecord {
        chain_id,
        height,
        time_unix_nanos: 0,
        hash,
        parent_hash,
        txs,
        block_events,
    }
}

fn chain(rng: &mut Rng, heights: u64) -> Vec<BlockRecord> {
    // Few enough hashes that some transactions are included twice.
    let hashes = heights as usize * 6;
    let mut blocks = Vec::new();
    for height in 1..=heights {
        let txs = (0..rng.below(6) as u32).map(|index| {
            let mut hash = [7; 32];
            hash[..8].copy_from_slice(&(rng.below(hashes) as u64).to_be_bytes());
            let code = u32::from(rng.chance(30));
            tx(index, hash, code, events(rng))
        });
        let txs = txs.collect();
        blocks.push(block(height, txs, events(rng)));
    }
    blocks
}

fn store(blocks: &[BlockRecord]) -> MemStore {
    let store = MemStore::default();
    store.append(blocks).unwrap();
    store
}

fn engine(store: &dyn ScanStore, latest: u64) -> Engine<'_> {
    Engine {
        store,
        first: 1,
        latest,
        check: &|| Ok(()),
    }
}

/// A condition of a generated query, with its meaning for the oracle.
#[derive(Clone, Debug)]
enum Want {
    Height(&'static str, i64),
    HeightContains(char),
    Exists(&'static str),
    Text(&'static str, &'static str),
    Contains(&'static str, &'static str),
    Number(&'static str, &'static str, (&'static str, i64, bool)),
}

const OPS: [&str; 5] = ["=", "<", "<=", ">", ">="];

fn compare(op: &str, a: i64, b: i64) -> bool {
    match op {
        "=" => a == b,
        "<" => a < b,
        "<=" => a <= b,
        ">" => a > b,
        _ => a >= b,
    }
}

fn wants(rng: &mut Rng, heights: i64, blocks: bool) -> Vec<Want> {
    let mut wants = Vec::new();
    for _ in 0..1 + rng.below(4) {
        let tag = rng.pick(&TAGS);
        wants.push(match rng.below(10) {
            0 | 1 => {
                let op = if rng.chance(10) {
                    "="
                } else {
                    rng.pick(&OPS[1..])
                };
                Want::Height(op, rng.below(heights as usize + 1) as i64)
            }
            2 if !blocks => Want::HeightContains(rng.pick(&['1', '2', '9'])),
            2 | 3 => Want::Exists(tag),
            4 | 5 => Want::Text(tag, rng.pick(&VALUES).0),
            6 => Want::Contains(tag, rng.pick(&["1", "b", "", " "])),
            _ => Want::Number(tag, rng.pick(&OPS), rng.pick(&NUMBERS)),
        });
    }
    wants
}

fn write_query(wants: &[Want], height_key: &str) -> String {
    let parts: Vec<_> = wants
        .iter()
        .map(|want| match want {
            Want::Height(op, h) => format!("{height_key} {op} {h}"),
            Want::HeightContains(c) => format!("{height_key} CONTAINS '{c}'"),
            Want::Exists(tag) => format!("{tag} EXISTS"),
            Want::Text(tag, v) => format!("{tag} = '{v}'"),
            Want::Contains(tag, v) => format!("{tag} CONTAINS '{v}'"),
            Want::Number(tag, op, n) => format!("{tag}{op}{}", n.0),
        })
        .collect();
    parts.join(" AND ")
}

fn height_ok(wants: &[Want], height: u64) -> bool {
    wants.iter().all(|want| match want {
        Want::Height(op, h) => compare(op, height as i64, *h),
        Want::HeightContains(c) => height.to_string().contains(*c),
        _ => true,
    })
}

/// The indexed values of `tag` in these events.
fn values<'e>(
    events: &'e [Event],
    tag: &'e str,
) -> impl Iterator<Item = &'e str> {
    let attributes =
        events.iter().filter(|e| !e.kind.is_empty()).flat_map(|e| {
            e.attributes
                .iter()
                .filter(|a| a.index && !a.key.is_empty())
                .map(move |a| (e, a))
        });
    attributes
        .filter(move |(e, a)| [e.kind.as_str(), &a.key].join(".") == tag)
        .map(|(_, a)| a.value.as_str())
}

/// Evaluates the conditions on loaded events. `trims` is set for transactions.
fn events_ok(wants: &[Want], events: &[Event], trims: bool) -> bool {
    let is_range = |op: &str, n: &(&str, i64, bool)| op != "=" || n.2;
    wants.iter().all(|want| match want {
        Want::Height(..) | Want::HeightContains(_) => true,
        Want::Exists(tag) => values(events, tag).next().is_some(),
        Want::Text(tag, text) => values(events, tag).any(|v| v == *text),
        Want::Contains(tag, text) => {
            values(events, tag).any(|v| v.contains(text))
        }
        Want::Number(tag, op, n) if !is_range(op, n) => {
            values(events, tag).any(|v| v == n.0)
        }
        Want::Number(tag, ..) => {
            // One value has to satisfy all ranges on the same attribute.
            let ranges: Vec<_> = wants
                .iter()
                .filter_map(|w| match w {
                    Want::Number(t, op, n) if t == tag && is_range(op, n) => {
                        Some((op, n))
                    }
                    _ => None,
                })
                .collect();
            let decimal = ranges.iter().any(|(_, n)| n.2);
            values(events, tag).any(|v| {
                let (_, integer, any, spaced) =
                    *VALUES.iter().find(|row| row.0 == v).unwrap();
                let number = if decimal { any } else { integer };
                let number = number.filter(|_| trims || !spaced);
                number.is_some_and(|x| {
                    ranges.iter().all(|(op, n)| compare(op, x, n.1))
                })
            })
        }
    })
}

/// The positions that hashes resolve to: the last inclusion of each.
fn canonical(blocks: &[BlockRecord]) -> Vec<(u64, u32)> {
    let mut best = BTreeMap::new();
    for block in blocks {
        for tx in &block.txs {
            best.insert(tx.hash, (block.height, tx.index));
        }
    }
    best.into_values().collect()
}

fn txs(
    blocks: &[BlockRecord],
    ok: impl Fn(u64, &TxRecord) -> bool,
) -> Vec<(u64, TxRecord)> {
    let canonical = canonical(blocks);
    let all = blocks
        .iter()
        .flat_map(|b| b.txs.iter().map(move |tx| (b.height, tx)));
    all.filter(|(h, tx)| canonical.contains(&(*h, tx.index)) && ok(*h, tx))
        .map(|(h, tx)| (h, tx.clone()))
        .collect()
}

/// Checks one page against the full list of expected results.
fn check_page<T: Clone + PartialEq + std::fmt::Debug>(
    rng: &mut Rng,
    mut expected: Vec<T>,
    label: &str,
    search: impl Fn(PageRequest) -> Result<Page<T>>,
) {
    let per_page = 1 + rng.below(7);
    let pages = expected.len().div_ceil(per_page).max(1);
    let page = 1 + rng.below(pages);
    let reverse = rng.chance(50);
    if reverse {
        expected.reverse();
    }
    let request = |page: usize| PageRequest {
        page: Some(page as i64),
        per_page: Some(per_page as i64),
        reverse,
    };
    let got = search(request(page)).unwrap_or_else(|e| panic!("{label}: {e}"));
    let items: Vec<_> = expected
        .iter()
        .skip((page - 1) * per_page)
        .take(per_page)
        .cloned()
        .collect();
    assert_eq!(got.total, expected.len() as u64, "total of {label}");
    assert_eq!(
        got.items, items,
        "page {page} by {per_page}, reverse {reverse}, of {label}"
    );

    let error = search(request(pages + 1)).unwrap_err().to_string();
    let message = format!(
        "page should be within [1, {pages}] range, given {}",
        pages + 1
    );
    assert!(error.ends_with(&message), "{label}: {error}");
}

/// Small chains reach every combination. The long one makes streams fall far
/// enough behind each other to reopen.
const CHAINS: [(u64, usize); 9] = [
    (1, 200),
    (3, 300),
    (12, 600),
    (12, 600),
    (40, 600),
    (40, 600),
    (80, 400),
    (80, 400),
    (700, 250),
];

#[test]
fn random_queries_match_brute_force() {
    let mut rng = Rng(0x9e37_79b9_7f4a_7c15);
    let (mut nonempty, mut several) = (0, 0);
    for (heights, queries) in CHAINS {
        let blocks = chain(&mut rng, heights);
        let store = store(&blocks);
        let engine = engine(&store, heights);
        for _ in 0..queries {
            let want = wants(&mut rng, heights as i64, false);
            let query = write_query(&want, "tx.height");
            let expected = txs(&blocks, |h, tx| {
                height_ok(&want, h) && events_ok(&want, &tx.events, true)
            });
            nonempty += usize::from(!expected.is_empty());
            several += usize::from(want.len() > 1 && expected.len() > 5);
            check_page(&mut rng, expected, &query, |page| {
                engine.tx_search(&query, page)
            });

            let want = wants(&mut rng, heights as i64, true);
            let query = write_query(&want, "block.height");
            let only_heights =
                want.iter().all(|w| matches!(w, Want::Height(..)));
            let matching = blocks.iter().filter(|b| {
                let one =
                    |e: &Event| events_ok(&want, std::slice::from_ref(e), false);
                height_ok(&want, b.height)
                    && (only_heights || b.block_events.iter().any(one))
            });
            let expected = matching.map(|b| b.height).collect();
            check_page(&mut rng, expected, &query, |page| {
                engine.block_search(&query, page)
            });
        }
    }
    // Guard against a generator that only makes empty results.
    assert!(
        nonempty > 1000 && several > 100,
        "{nonempty} nonempty, {several} with several"
    );
}

#[test]
fn random_filters_match_brute_force() {
    let mut rng = Rng(42);
    for (heights, queries) in CHAINS {
        let blocks = chain(&mut rng, heights);
        let store = store(&blocks);
        let engine = engine(&store, heights);
        for _ in 0..queries {
            let mut filter = TxFilter {
                min_height: 1 + rng.below(heights as usize) as i64,
                max_height: heights as i64,
                ..Default::default()
            };
            for _ in 0..rng.below(3) {
                // The index cannot tell ("a", "b.k") from ("a.b", "k").
                let mut group = EventGroup {
                    kind: rng.pick(&["m", "a", "a.b"]).into(),
                    ..Default::default()
                };
                for _ in 0..rng.below(3) {
                    let mut a = AttributeFilter {
                        key: rng.pick(&["k", "v", "b.k"]).into(),
                        ..Default::default()
                    };
                    match rng.below(3) {
                        0 => a.eq = Some(rng.pick(&VALUES).0.into()),
                        1 => a.json_string_eq = Some("3".into()),
                        _ => a.exists = true,
                    }
                    group.attributes.push(a);
                }
                filter.events.push(group);
            }
            let one = |e: &Event, a: &AttributeFilter| {
                let mut found =
                    e.attributes.iter().filter(|x| x.index && x.key == a.key);
                match (&a.eq, &a.json_string_eq) {
                    (Some(v), _) => found.any(|x| x.value == *v),
                    (_, Some(_)) => found.any(|x| x.value == "\"3\""),
                    _ => found.next().is_some(),
                }
            };
            let expected = txs(&blocks, |h, tx| {
                h as i64 >= filter.min_height
                    && filter.events.iter().all(|g| {
                        let mut events =
                            tx.events.iter().filter(|e| e.kind == g.kind);
                        events.any(|e| g.attributes.iter().all(|a| one(e, a)))
                    })
            });
            let label = format!("{filter:?}");
            check_page(&mut rng, expected, &label, |page| {
                engine.tx_filter(&filter, page)
            });
        }
    }
}

fn hex(hash: &[u8]) -> String {
    hash.iter().map(|b| format!("{b:02X}")).collect()
}

fn transfer(to: &str) -> Vec<Event> {
    let attribute = Attribute {
        key: "to".into(),
        value: to.into(),
        index: true,
    };
    vec![Event {
        kind: "transfer".into(),
        attributes: vec![attribute],
    }]
}

#[test]
fn hash_queries_check_the_other_conditions() {
    let blocks = [
        block(1, vec![tx(0, [1; 32], 0, transfer("old"))], vec![]),
        block(
            2,
            vec![
                tx(0, [2; 32], 0, transfer("bob")),
                tx(1, [1; 32], 5, transfer("ann")),
            ],
            vec![],
        ),
    ];
    let store = store(&blocks);
    let engine = engine(&store, 2);
    let ann = hex(&[1; 32]);
    let count = |query: String| {
        engine
            .tx_search(&query, PageRequest::default())
            .unwrap()
            .total
    };
    assert_eq!(count(format!("tx.hash='{ann}'")), 1);
    assert_eq!(count(format!("tx.hash='{ann}' AND transfer.to='ann'")), 1);
    assert_eq!(count(format!("tx.hash='{ann}' AND transfer.to='bob'")), 0);
    // The last inclusion replaces the first, even though it failed.
    assert_eq!(count(format!("tx.hash='{ann}' AND tx.height=1")), 0);
    assert_eq!(count("transfer.to='old'".into()), 0);
    assert_eq!(
        count(format!("tx.hash='{ann}' AND tx.hash='{}'", hex(&[2; 32]))),
        0
    );
    assert_eq!(count("tx.hash='AB'".into()), 0);
    assert_eq!(count("tx.height>0".into()), 2);
    assert_eq!(count("transfer EXISTS".into()), 0);

    let page = |hash: &str| {
        let filter = TxFilter {
            hash: hash.into(),
            ..Default::default()
        };
        engine.tx_filter(&filter, PageRequest::default())
    };
    assert_eq!(page(&format!("0x{ann}")).unwrap().items[0].0, 2);
    assert_eq!(page(&hex(&[9; 32])).unwrap().total, 0);
    assert!(page("AB").is_err());
}

#[test]
fn heights_outside_coverage_are_errors() {
    let block = |height| {
        block(
            height,
            vec![tx(0, [height as u8; 32], 0, transfer("ann"))],
            vec![],
        )
    };
    let store = store(&[block(3), block(4), block(5), block(9)]);
    let engine = engine(&store, 12);
    let missing = |result: Result<u64>| match result {
        Err(Error::NotCovered { from, to }) => (from, to),
        other => panic!("{other:?}"),
    };
    let txs = |q: &str| {
        engine
            .tx_search(q, PageRequest::default())
            .map(|page| page.total)
    };
    let blocks = |q: &str| {
        engine
            .block_search(q, PageRequest::default())
            .map(|page| page.total)
    };

    assert_eq!(missing(txs("transfer.to='ann'")), (1, 2));
    assert_eq!(missing(txs("transfer.to='nobody' AND tx.height>3")), (6, 8));
    assert_eq!(missing(txs("tx.height>=9 AND tx.height<=11")), (10, 11));
    assert_eq!(missing(blocks("block.height=11")), (11, 11));
    assert_eq!(
        missing(txs(&format!("tx.hash='{}'", hex(&[77; 32])))),
        (1, 2)
    );
    assert_eq!(txs(&format!("tx.hash='{}'", hex(&[9; 32]))).unwrap(), 1);
    assert_eq!(txs("tx.height>=3 AND tx.height<=5").unwrap(), 3);
    // Without an upper bound inside the chain, the last indexed height is it.
    assert_eq!(txs("tx.height>8").unwrap(), 1);
    assert_eq!(txs("tx.height>8 AND tx.height<99999999").unwrap(), 1);
    // Clients poll above the newest height they have seen.
    for poll in [
        "tx.height>9",
        "tx.height>=10",
        "tx.height>500",
        "tx.height>9 AND transfer.to='ann'",
        // An upper bound above the chain is the same as none.
        "tx.height>9 AND tx.height<=13",
        "tx.height>12 AND tx.height<=13",
        "tx.height>12 AND tx.height<5000",
    ] {
        assert_eq!(txs(poll).unwrap(), 0, "{poll}");
    }
    assert_eq!(blocks("block.height>9").unwrap(), 0);
    // An upper bound names heights that the answer has to include.
    assert_eq!(missing(txs("tx.height=10")), (10, 10));
    assert_eq!(missing(txs("tx.height>9 AND tx.height<=11")), (10, 11));
    // The chain can have grown since `latest` was read.
    assert_eq!(missing(txs("tx.height=13")), (13, 13));
    assert_eq!(missing(txs("tx.height>9 AND tx.height<=12")), (10, 12));
    assert_eq!(blocks("block.height<3 AND block.height>5").unwrap(), 0);
    assert_eq!(txs("tx.height<1").unwrap(), 0);

    // An index that starts at height 3 on purpose.
    let late = Engine { first: 3, ..engine };
    let txs = |q: &str| {
        late.tx_search(q, PageRequest::default())
            .map(|page| page.total)
    };
    assert_eq!(txs("tx.height<=5").unwrap(), 3);
    assert_eq!(missing(txs("tx.height<=2")), (1, 2));
    assert_eq!(missing(txs("tx.height>=2 AND tx.height<=4")), (2, 2));

    // Nothing that is meant to be indexed is there yet.
    let ahead = Engine {
        first: 11,
        ..engine
    };
    let result = ahead.tx_search("transfer.to='ann'", PageRequest::default());
    assert_eq!(missing(result.map(|page| page.total)), (11, 12));

    // While the chain's height is unknown, no upper bound can be cut short.
    let unknown = Engine {
        latest: u64::MAX,
        ..engine
    };
    let result = unknown
        .tx_search("tx.height>8 AND tx.height<20", PageRequest::default());
    assert_eq!(missing(result.map(|page| page.total)), (10, 19));
    let result = unknown
        .tx_search("tx.height>9 AND tx.height<20", PageRequest::default());
    assert_eq!(missing(result.map(|page| page.total)), (10, 19));

    let empty = MemStore::default();
    let empty = Engine {
        store: &empty,
        ..engine
    };
    let result = empty.tx_search("transfer.to='ann'", PageRequest::default());
    assert_eq!(missing(result.map(|page| page.total)), (1, 12));
}

#[test]
fn page_sizes_follow_the_node() {
    let blocks: Vec<_> = (1..=250)
        .map(|height| block(height, vec![], vec![]))
        .collect();
    let store = store(&blocks);
    let engine = engine(&store, 250);
    let len = |per_page| {
        let request = PageRequest {
            per_page,
            ..Default::default()
        };
        engine
            .block_search("block.height>0", request)
            .unwrap()
            .items
            .len()
    };
    assert_eq!(
        [
            len(None),
            len(Some(-1)),
            len(Some(0)),
            len(Some(7)),
            len(Some(5000))
        ],
        [30, 30, 30, 7, 100]
    );
    for page in [0, -1, i64::MIN, i64::MAX] {
        let request = PageRequest {
            page: Some(page),
            ..Default::default()
        };
        assert!(engine.block_search("block.height>0", request).is_err());
    }
}

/// Counts live bytes of the current thread to measure a search.
struct CountingAllocator;

thread_local! {
    static LIVE: Cell<isize> = const { Cell::new(0) };
    static PEAK: Cell<isize> = const { Cell::new(0) };
}

fn track(bytes: isize) {
    // The thread can still free memory while its locals are torn down.
    let _ = LIVE.try_with(|live| {
        live.set(live.get() + bytes);
        let _ = PEAK.try_with(|peak| peak.set(peak.get().max(live.get())));
    });
}

unsafe impl GlobalAlloc for CountingAllocator {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        track(layout.size() as isize);
        System.alloc(layout)
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        track(-(layout.size() as isize));
        System.dealloc(ptr, layout)
    }
}

#[global_allocator]
static ALLOCATOR: CountingAllocator = CountingAllocator;

/// A chain with ten transactions per block that computes its rows instead of
/// storing them. `x.all` is on every transaction and `x.rare` on one in 5,000.
#[derive(Default)]
struct Computed {
    heights: u64,
    receipts: AtomicUsize,
    items: AtomicUsize,
    counts: bool,
}

impl Computed {
    fn rows(
        &self,
        every: u64,
        (from, to): (u64, u64),
        reverse: bool,
    ) -> impl Iterator<Item = Position> + '_ {
        let (mut from, mut to) = (from * 10, (to.min(self.heights) + 1) * 10);
        std::iter::from_fn(move || {
            while from < to {
                let n = if reverse { to - 1 } else { from };
                if reverse {
                    to -= 1
                } else {
                    from += 1
                }
                if n % every == 0 {
                    self.items.fetch_add(1, Relaxed);
                    let (height, tx) = (n / 10, Some((n % 10) as u32));
                    return Some(Position {
                        height,
                        tx,
                        event: Some(0),
                    });
                }
            }
            None
        })
    }
}

impl SearchStore for Computed {
    fn coverage(&self) -> Result<Vec<(u64, u64)>> {
        Ok(vec![(1, self.heights)])
    }
    fn append(&self, _: &[BlockRecord]) -> Result<()> {
        unimplemented!()
    }
    fn tx(&self, _: u64, index: u32) -> Result<Option<TxRecord>> {
        self.receipts.fetch_add(1, Relaxed);
        Ok(Some(tx(index, [0; 32], 0, vec![])))
    }
    fn tx_by_hash(&self, _: &[u8; 32]) -> Result<Option<(u64, TxRecord)>> {
        Ok(None)
    }
    fn positions<'a>(
        &'a self,
        _: &str,
        key: &str,
        _: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>> {
        let every = if key == "rare" { 5000 } else { 1 };
        Ok(Box::new(self.rows(every, heights, reverse).map(Ok)))
    }
}

impl ScanStore for Computed {
    /// Like a store that decodes a block per height to find the values.
    fn scan<'a>(
        &'a self,
        events: EventsOf,
        _: &str,
        key: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<ValueIter<'a>> {
        assert!(heights.1 - heights.0 < MAX_SCAN_HEIGHTS);
        if key == "absent" || events == EventsOf::Blocks {
            self.items
                .fetch_add((heights.1 - heights.0 + 1) as usize, Relaxed);
            return Ok(Box::new(std::iter::empty()));
        }
        let rows = self.rows(1, heights, reverse);
        Ok(Box::new(rows.map(|p| Ok((p, "5".into())))))
    }
    fn tx_positions<'a>(
        &'a self,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>> {
        Ok(Box::new(self.rows(1, heights, reverse).map(Ok)))
    }
    fn count_txs(
        &self,
        _: &str,
        _: &str,
        _: &str,
        heights: (u64, u64),
        _: &dyn Fn() -> Result<()>,
    ) -> Result<Option<u64>> {
        Ok(self.counts.then(|| (heights.1 - heights.0 + 1) * 10))
    }
    fn is_canonical(&self, _: u64, _: u32) -> Result<bool> {
        Ok(true)
    }
}

#[test]
fn memory_does_not_grow_with_matches() {
    let peak = |heights: u64, query: &str, reverse: bool| {
        let store = Computed {
            heights,
            ..Default::default()
        };
        let engine = engine(&store, heights);
        let request = PageRequest {
            page: Some(3),
            per_page: Some(100),
            reverse,
        };
        let before = LIVE.get();
        PEAK.set(before);
        let page = engine.tx_search(query, request).unwrap();
        assert_eq!((page.total, page.items.len()), (heights * 10, 100));
        assert_eq!(
            store.receipts.load(Relaxed),
            100,
            "only the page loads receipts"
        );
        PEAK.get() - before
    };
    for query in [
        "x.all='1'",
        "x.all='1' AND x.n>4 AND x.n<6 AND x.m EXISTS",
        "tx.height>0",
    ] {
        for reverse in [false, true] {
            let (small, large) =
                (peak(100, query, reverse), peak(100_000, query, reverse));
            assert_eq!(
                small, large,
                "{query}: a thousand times the matches, same peak"
            );
            assert!(large < 64 << 10, "{query}: {large} bytes");
        }
    }
}

#[test]
fn a_rare_condition_skips_through_a_dense_one() {
    for query in ["x.all='1' AND x.rare='1'", "x.n>=5 AND x.rare='1'"] {
        for reverse in [false, true] {
            let store = Computed {
                heights: 100_000,
                ..Default::default()
            };
            let request = PageRequest {
                reverse,
                ..Default::default()
            };
            let page =
                engine(&store, 100_000).tx_search(query, request).unwrap();
            assert_eq!(page.total, 200);
            // 200 matches among a million items of the dense stream.
            assert!(
                store.items.load(Relaxed) < 40_000,
                "{query}: {} items",
                store.items.load(Relaxed)
            );
        }
    }
}

#[test]
fn a_scan_that_finds_nothing_can_be_stopped() {
    let store = Computed {
        heights: 1_000_000,
        ..Default::default()
    };
    let calls = Cell::new(0);
    let check = || {
        calls.set(calls.get() + 1);
        if calls.get() == 20 {
            Err(Error::Query("deadline".into()))
        } else {
            Ok(())
        }
    };
    let engine = Engine {
        check: &check,
        ..engine(&store, 1_000_000)
    };
    let page = PageRequest::default();
    assert!(engine.tx_search("x.absent EXISTS", page).is_err());
    calls.set(0);
    assert!(engine.block_search("x.absent EXISTS", page).is_err());
    assert!(store.items.load(Relaxed) < 2 * 20 * MAX_SCAN_HEIGHTS as usize);
}

#[test]
fn an_index_limits_scans_to_its_candidates() {
    let eq = |key: &str, v: &str| AttributeFilter {
        key: key.into(),
        eq: Some(v.into()),
        ..Default::default()
    };
    let exists = |key: &str| AttributeFilter {
        key: key.into(),
        exists: true,
        ..Default::default()
    };
    let group = |attributes| EventGroup {
        kind: "x".into(),
        attributes,
    };
    // The scan comes first in the query and is in a group of its own.
    let filter = TxFilter {
        events: vec![
            group(vec![exists("absent")]),
            group(vec![eq("rare", "1")]),
        ],
        ..Default::default()
    };
    for reverse in [false, true] {
        let store = Computed {
            heights: 100_000,
            ..Default::default()
        };
        let engine = engine(&store, 100_000);
        let request = PageRequest {
            reverse,
            ..Default::default()
        };
        let query = "x.absent EXISTS AND x.rare='1'";
        assert_eq!(engine.tx_search(query, request).unwrap().total, 0);
        assert_eq!(engine.tx_filter(&filter, request).unwrap().total, 0);
        // 200 candidates in 100,000 heights, one block read for each.
        let items = store.items.load(Relaxed);
        assert!(items < 2_000, "{items}");
    }
}

#[test]
fn a_known_total_reads_no_further_than_the_page() {
    let store = Computed {
        heights: 100_000,
        counts: true,
        ..Default::default()
    };
    let engine = engine(&store, 100_000);
    let page = |page, reverse| {
        let request = PageRequest {
            page: Some(page),
            per_page: Some(10),
            reverse,
        };
        engine.tx_search("x.all='1'", request)
    };
    let heights = |page: Page<(u64, TxRecord)>| {
        assert_eq!((page.total, page.items.len()), (1_000_000, 10));
        page.items[0].0
    };
    assert_eq!(heights(page(3, false).unwrap()), 3);
    assert_eq!(heights(page(3, true).unwrap()), 99_998);
    let items = store.items.load(Relaxed);
    assert!(items < 500, "{items}");
    // The page is checked before any match is read.
    let error = page(100_001, false).unwrap_err().to_string();
    assert!(
        error.ends_with("within [1, 100000] range, given 100001"),
        "{error}"
    );
    assert!(store.items.load(Relaxed) < items + 100);
}

#[test]
fn the_caller_can_stop_a_search() {
    let store = Computed {
        heights: 100_000,
        ..Default::default()
    };
    let calls = Cell::new(0);
    let check = || {
        calls.set(calls.get() + 1);
        if calls.get() == 3 {
            Err(Error::Query("deadline".into()))
        } else {
            Ok(())
        }
    };
    let engine = Engine {
        check: &check,
        ..engine(&store, 100_000)
    };
    let error = engine
        .tx_search("x.all='1'", PageRequest::default())
        .unwrap_err();
    assert!(error.to_string().ends_with("deadline"));
    assert!(store.items.load(Relaxed) < 10_000);
}

/// Commits its last block while a search reads the coverage.
struct Committing(MemStore, std::sync::Mutex<Option<BlockRecord>>);

impl SearchStore for Committing {
    fn coverage(&self) -> Result<Vec<(u64, u64)>> {
        if let Some(block) = self.1.lock().unwrap().take() {
            self.0.append(&[block])?;
        }
        self.0.coverage()
    }

    fn append(&self, blocks: &[BlockRecord]) -> Result<()> {
        self.0.append(blocks)
    }

    fn tx(&self, height: u64, index: u32) -> Result<Option<TxRecord>> {
        self.0.tx(height, index)
    }

    fn tx_by_hash(&self, hash: &[u8; 32]) -> Result<Option<(u64, TxRecord)>> {
        self.0.tx_by_hash(hash)
    }

    fn positions<'a>(
        &'a self,
        kind: &str,
        key: &str,
        value: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>> {
        self.0.positions(kind, key, value, heights, reverse)
    }
}

impl ScanStore for Committing {
    fn scan<'a>(
        &'a self,
        events: EventsOf,
        kind: &str,
        key: &str,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<ValueIter<'a>> {
        self.0.scan(events, kind, key, heights, reverse)
    }

    fn tx_positions<'a>(
        &'a self,
        heights: (u64, u64),
        reverse: bool,
    ) -> Result<PositionIter<'a>> {
        self.0.tx_positions(heights, reverse)
    }

    fn is_canonical(&self, height: u64, index: u32) -> Result<bool> {
        self.0.is_canonical(height, index)
    }
}

/// The hash is read before the coverage. A block that is indexed in between
/// must not turn an existing transaction into one that does not exist.
#[test]
fn a_transaction_indexed_during_its_lookup_is_found() {
    let hash = [0xab; 32];
    let mut blocks = chain(&mut Rng(1), 4);
    let index = blocks[3].txs.len() as u32;
    blocks[3].txs.push(tx(index, hash, 0, vec![]));
    let text: String = hash.iter().map(|b| format!("{b:02X}")).collect();
    let search = |by_filter: bool| {
        let store =
            Committing(MemStore::default(), Some(blocks[3].clone()).into());
        store.append(&blocks[..3]).unwrap();
        let engine = engine(&store, 4);
        let page = PageRequest::default();
        let found = if by_filter {
            let filter = TxFilter {
                hash: text.clone(),
                ..Default::default()
            };
            engine.tx_filter(&filter, page)
        } else {
            engine.tx_search(&format!("tx.hash='{text}'"), page)
        };
        found.unwrap()
    };
    for by_filter in [false, true] {
        let page = search(by_filter);
        assert_eq!(page.total, 1, "by filter: {by_filter}");
        assert_eq!(page.items[0].0, 4);
    }
}

#[path = "parity_test.rs"]
mod parity;
