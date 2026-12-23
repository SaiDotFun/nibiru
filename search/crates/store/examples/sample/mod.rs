//! Reads the output of `sample_blocks.py`.

use std::error::Error;

use nibiru_search_types::{Attribute, BlockRecord, Event, TxRecord};
use serde_json::Value;
use sha2::{Digest, Sha256};

fn text(v: &Value) -> String {
    v.as_str().unwrap_or_default().to_string()
}

fn number(v: &Value) -> i64 {
    v.as_str().and_then(|s| s.parse().ok()).unwrap_or_default()
}

fn list(v: &Value) -> &[Value] {
    v.as_array().map_or(&[], Vec::as_slice)
}

/// Decodes standard base64.
fn base64(v: &Value) -> Vec<u8> {
    let (mut out, mut bits, mut held) = (Vec::new(), 0u32, 0);
    for c in v.as_str().unwrap_or_default().bytes() {
        let digit = match c {
            b'A'..=b'Z' => c - b'A',
            b'a'..=b'z' => c - b'a' + 26,
            b'0'..=b'9' => c - b'0' + 52,
            b'+' => 62,
            b'/' => 63,
            _ => break,
        };
        bits = bits << 6 | u32::from(digit);
        held += 6;
        if held >= 8 {
            held -= 8;
            out.push((bits >> held) as u8);
        }
    }
    out
}

fn events(value: &Value) -> Vec<Event> {
    let attribute = |a: &Value| Attribute {
        key: text(&a["key"]),
        value: text(&a["value"]),
        index: a["index"].as_bool().unwrap_or_default(),
    };
    list(value)
        .iter()
        .map(|e| Event {
            kind: text(&e["type"]),
            attributes: list(&e["attributes"]).iter().map(attribute).collect(),
        })
        .collect()
}

pub fn block_hash(height: u64) -> [u8; 32] {
    Sha256::digest(height.to_be_bytes()).into()
}

/// Block hashes and times are made up; the examples do not need them.
pub fn load(path: &str) -> Result<Vec<BlockRecord>, Box<dyn Error>> {
    let mut blocks = Vec::new();
    for line in std::fs::read_to_string(path)?.lines() {
        let block: Value = serde_json::from_str(line)?;
        let height = block["height"].as_u64().ok_or("block without a height")?;
        let results = &block["results"];
        let (bodies, outcomes) =
            (list(&block["txs"]), list(&results["txs_results"]));
        if results["height"].as_str().is_none() || bodies.len() != outcomes.len()
        {
            return Err(format!("incomplete sample at height {height}").into());
        }
        let tx = |(i, (body, t)): (usize, (&Value, &Value))| {
            let bytes = base64(body);
            TxRecord {
                index: i as u32,
                hash: Sha256::digest(&bytes).into(),
                bytes,
                code: t["code"].as_u64().unwrap_or_default() as u32,
                codespace: text(&t["codespace"]),
                data: base64(&t["data"]),
                log: text(&t["log"]),
                info: text(&t["info"]),
                gas_wanted: number(&t["gas_wanted"]),
                gas_used: number(&t["gas_used"]),
                events: events(&t["events"]),
            }
        };
        // Older heights list block events by phase.
        let block_events = [
            "begin_block_events",
            "finalize_block_events",
            "end_block_events",
        ]
        .iter()
        .flat_map(|phase| events(&results[phase]))
        .collect();
        blocks.push(BlockRecord {
            chain_id: "cataclysm-1".into(),
            height,
            time_unix_nanos: 1_700_000_000_000_000_000
                + height as i64 * 1_500_000_000,
            hash: block_hash(height),
            parent_hash: block_hash(height - 1),
            txs: bodies.iter().zip(outcomes).enumerate().map(tx).collect(),
            block_events,
        });
    }
    Ok(blocks)
}
