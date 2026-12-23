//! Writes random searches with this engine's answers, for the Go test in
//! `../parity` to compare with the node's own indexers.

use serde_json::{json, Value};

use super::*;

const NUMBERS: [&str; 24] = [
    "007",
    " 3 ",
    "\"3\"",
    "\"1.50\"",
    "+3",
    "1.",
    "-.5",
    ".",
    "1e3",
    "0x3",
    "1_0",
    "99999999999999999999999",
    "2024-01-02",
    "\"2024-01-02\"",
    "2024-01-02T03:04:05Z",
    "2024-01-02T03:04:05.123456789123Z",
    "2024-01-02T10:04:05+07:00",
    "2024-01-02T3:04:05Z",
    "2024-01-02T03:04:05,5Z",
    "2024-13-02",
    "T",
    "\"\\u0033\"",
    "\"3\" ",
    "3\n",
];
const OPERANDS: [&str; 15] = [
    "0",
    "3",
    "12",
    "007",
    "1.5",
    "3.0",
    "3.",
    "99999999999999999999998",
    "99999999999999999999999.5",
    "DATE 2024-01-02",
    "DATE 2026-01-03",
    "TIME 2024-01-02T03:04:05Z",
    "TIME 2024-01-02T10:04:05+07:00",
    "TIME 2024-01-02T03:04:05.123456789Z",
    "TIME 2024-01-02T3:04:05Z",
];
const NOISE: [char; 14] = [
    '(', ')', ' ', '\'', '=', '<', '.', '5', 'x', 'é', '\t', '-', '\u{a0}', '/',
];

/// A random attribute of a transaction or block, as a tag and its value.
fn sample(rng: &mut Rng, blocks: &[BlockRecord]) -> (String, String) {
    loop {
        let block = &blocks[rng.below(blocks.len())];
        let events = match block.txs.len() {
            n if n > 0 && rng.chance(60) => &block.txs[rng.below(n)].events,
            _ => &block.block_events,
        };
        if events.is_empty() {
            continue;
        }
        let event = &events[rng.below(events.len())];
        if !event.attributes.is_empty() {
            let a = &event.attributes[rng.below(event.attributes.len())];
            return (format!("{}.{}", event.kind, a.key), a.value.clone());
        }
    }
}

fn condition(
    rng: &mut Rng,
    blocks: &[BlockRecord],
    from: &BlockRecord,
) -> String {
    let op = rng.pick(&["=", "<", "<=", ">", ">="]);
    if rng.chance(25) {
        let key = rng.pick(&["tx.height", "block.height"]);
        return format!("{key}{op}{}", rng.below(blocks.len() + 1));
    }
    // Conditions on one block have a chance to match together.
    let one = std::slice::from_ref(from);
    let empty = from.txs.is_empty() && from.block_events.is_empty();
    let anywhere = empty || rng.chance(20);
    let (tag, value) = sample(rng, if anywhere { blocks } else { one });
    let start: String = value.chars().skip(1).take(4).collect();
    match rng.below(10) {
        0 | 1 => format!("{tag} EXISTS"),
        2 => format!("{tag} CONTAINS '{start}'"),
        3..=5 => format!("{tag}{op}{}", rng.pick(&OPERANDS)),
        _ => format!("{tag}='{value}'"),
    }
}

fn query(rng: &mut Rng, blocks: &[BlockRecord]) -> String {
    let from = rng.pick(blocks);
    let count = 1 + rng.below(4);
    let mut parts: Vec<_> =
        (0..count).map(|_| condition(rng, blocks, &from)).collect();
    if !from.txs.is_empty() && rng.chance(10) {
        parts.push(format!("tx.hash='{}'", hex(&rng.pick(&from.txs).hash)));
    }
    let query = parts.join(if rng.chance(3) { " OR " } else { " AND " });
    let mut chars: Vec<char> = query.chars().collect();
    while rng.chance(8) {
        let at = rng.below(chars.len());
        match rng.chance(50) {
            true => drop(chars.remove(at)),
            false => chars.insert(at, rng.pick(&NOISE)),
        }
    }
    chars.into_iter().collect()
}

fn filter(rng: &mut Rng, blocks: &[BlockRecord]) -> Value {
    let from = rng.pick(blocks);
    let groups: Vec<_> = (0..rng.below(3)).map(|_| {
        let events: Vec<_> = from.txs.iter().flat_map(|tx| &tx.events).collect();
        if events.is_empty() || rng.chance(5) {
            return json!({"type": rng.pick(&["", "tx", "message"]), "attributes": [{"key": "hash"}]});
        }
        let event = events[rng.below(events.len())];
        let attributes = event.attributes.iter().take(rng.below(3)).map(|a| {
            let text = serde_json::from_str::<String>(&a.value);
            match (rng.below(4), text) {
                (0, _) => json!({"key": a.key, "exists": true}),
                (1, _) if rng.chance(20) => json!({"key": a.key, "exists": true, "eq": ""}),
                (1 | 2, Ok(text)) => json!({"key": a.key, "json_string_eq": text}),
                _ => json!({"key": a.key, "eq": a.value}),
            }
        });
        json!({"type": event.kind, "attributes": attributes.collect::<Vec<_>>()})
    }).collect();
    let height = |rng: &mut Rng| {
        if rng.chance(50) {
            0
        } else {
            rng.below(blocks.len() + 1)
        }
    };
    let mut filter = json!({
        "min_height": height(rng), "max_height": height(rng), "events": groups,
    });
    if rng.chance(15) && !from.txs.is_empty() {
        filter["hash"] = json!(format!("0x{}", hex(&rng.pick(&from.txs).hash)));
    }
    filter
}

/// Collects all pages, or the message of the error.
fn answer(search: impl Fn(PageRequest) -> Result<Page<(u64, u32)>>) -> Value {
    let mut found = Vec::new();
    for page in 1.. {
        let request = PageRequest {
            page: Some(page),
            per_page: Some(100),
            reverse: false,
        };
        match search(request) {
            Err(Error::Query(message)) => return json!({ "error": message }),
            // The node answers this with an empty or shorter result.
            Err(Error::NotCovered { .. }) => {
                return json!({ "not_covered": true })
            }
            Err(other) => panic!("{other}"),
            Ok(page) => {
                found.extend(page.items);
                if found.len() as u64 == page.total {
                    break;
                }
            }
        }
    }
    json!({ "found": found })
}

#[test]
#[ignore = "input for the Go comparison, see ../parity"]
fn write_parity_cases() {
    let path =
        |name| std::env::var(name).unwrap_or_else(|_| panic!("set {name}"));
    let input = std::fs::read_to_string(path("PARITY_BLOCKS")).unwrap();
    let mut blocks: Vec<BlockRecord> = input
        .lines()
        .map(|line| serde_json::from_str(line).unwrap())
        .collect();
    let mut rng = Rng(0x5eed);
    for block in &mut blocks {
        let events = block.txs.iter_mut().flat_map(|tx| &mut tx.events);
        for event in events.chain(&mut block.block_events) {
            for a in &mut event.attributes {
                if rng.chance(8) {
                    a.value = rng.pick(&NUMBERS).into();
                }
            }
        }
    }
    let store = store(&blocks);
    let engine = engine(&store, blocks.len() as u64);
    let txs = |page: Page<(u64, TxRecord)>| Page {
        items: page
            .items
            .iter()
            .map(|(height, tx)| (*height, tx.index))
            .collect(),
        total: page.total,
        heights: page.heights,
    };
    let cases = (0..5_000).map(|_| {
        let query = query(&mut rng, &blocks);
        let filter = filter(&mut rng, &blocks);
        let parsed: TxFilter = serde_json::from_value(filter.clone()).unwrap();
        json!({
            "query": query,
            "filter": filter,
            "tx": answer(|page| engine.tx_search(&query, page).map(txs)),
            "tx_filter": answer(|page| engine.tx_filter(&parsed, page).map(txs)),
            "block": answer(|page| engine.block_search(&query, page).map(|page| Page {
                items: page.items.iter().map(|height| (*height, 0)).collect(),
                total: page.total,
                heights: page.heights,
            })),
        })
    });
    let cases: Vec<_> = cases.collect();
    let output = json!({ "blocks": blocks, "cases": cases });
    std::fs::write(path("PARITY_CASES"), output.to_string()).unwrap();
}
