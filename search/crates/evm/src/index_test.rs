use std::collections::BTreeMap;

use base64::Engine;
use nibiru_search_types::{Attribute, Event, TxRecord};
use proptest::prelude::*;
use serde_json::{json, Value};

use super::*;
use crate::rpc::{call, RpcError};
use crate::tx::hex_to;

/// Mainnet blocks and what the Go node answers about them. The blocks hold
/// transactions of all kinds: rejected for their nonce and included again
/// later, reverted, calling precompiles, and not Ethereum at all. Transactions
/// are complete; events the index does not read are left out.
fn mainnet() -> (Vec<BlockRecord>, Vec<Value>) {
    let raw: Vec<Value> =
        serde_json::from_str(include_str!("../testdata/mainnet.json")).unwrap();
    let blocks = raw.iter().map(block).collect();
    (
        blocks,
        raw.into_iter().map(|mut b| b["go"].take()).collect(),
    )
}

fn text(v: &Value) -> String {
    v.as_str().unwrap().into()
}

fn events(v: &Value) -> Vec<Event> {
    let attribute = |a: &Value| Attribute {
        key: text(&a["key"]),
        value: text(&a["value"]),
        index: a["index"].as_bool().unwrap(),
    };
    v.as_array()
        .unwrap()
        .iter()
        .map(|e| Event {
            kind: text(&e["type"]),
            attributes: e["attributes"]
                .as_array()
                .unwrap()
                .iter()
                .map(attribute)
                .collect(),
        })
        .collect()
}

fn block(b: &Value) -> BlockRecord {
    let tx = |(i, t): (usize, &Value)| TxRecord {
        index: i as u32,
        hash: [0; 32],
        bytes: base64::engine::general_purpose::STANDARD
            .decode(text(&t["bytes"]))
            .unwrap(),
        code: t["code"].as_u64().unwrap() as u32,
        codespace: String::new(),
        data: vec![],
        log: text(&t["log"]),
        info: String::new(),
        gas_wanted: 0,
        gas_used: text(&t["gas_used"]).parse().unwrap(),
        events: events(&t["events"]),
    };
    BlockRecord {
        chain_id: "cataclysm-1".into(),
        height: b["height"].as_u64().unwrap(),
        time_unix_nanos: 0,
        hash: hex_to(&text(&b["hash"])),
        parent_hash: hex_to(&text(&b["parent"])),
        txs: b["txs"]
            .as_array()
            .unwrap()
            .iter()
            .enumerate()
            .map(tx)
            .collect(),
        block_events: events(&b["events"]),
    }
}

const CHAIN: &str = "cataclysm-1";

fn go_on() -> Result<()> {
    Ok(())
}

fn open(start: u64) -> (tempfile::TempDir, EvmIndex) {
    let dir = tempfile::tempdir().unwrap();
    let index = EvmIndex::open(dir.path(), CHAIN, start).unwrap();
    (dir, index)
}

fn ask(
    index: &EvmIndex,
    method: &str,
    arg: Value,
) -> std::result::Result<Value, RpcError> {
    call(index, Limits::default(), method, &json!([arg]), &go_on).unwrap()
}

#[test]
fn answers_like_the_go_node() {
    let (blocks, go) = mainnet();
    let (_dir, index) = open(1);
    // Newest first, as backfill delivers them.
    for block in blocks.iter().rev() {
        index.append(std::slice::from_ref(block)).unwrap();
    }
    index.append(&blocks).unwrap(); // nothing new

    let mut receipts = 0;
    for (block, go) in blocks.iter().zip(&go) {
        let height = format!("{:#x}", block.height);
        let range = json!({"fromBlock": height, "toBlock": height});
        assert_eq!(ask(&index, "eth_getLogs", range).unwrap(), go["logs"]);
        let hash = format!("0x{}", hex::encode(block.hash));
        let by_hash =
            ask(&index, "eth_getLogs", json!({"blockHash": hash})).unwrap();
        assert_eq!(by_hash, go["logs"]);

        // Go has no eth_getBlockReceipts, so compare with its single receipts.
        let mut here = BTreeMap::new();
        for (tx, receipt) in go["receipts"].as_object().unwrap() {
            let at = receipt["blockNumber"].as_str().unwrap();
            if blocks.iter().any(|b| format!("{:#x}", b.height) == at) {
                assert_eq!(
                    ask(&index, "eth_getTransactionReceipt", json!(tx)).unwrap(),
                    *receipt
                );
                let logs = ask(&index, "eth_getTransactionLogs", json!(tx));
                if receipt["status"] == "0x1" {
                    assert_eq!(logs.unwrap(), receipt["logs"]);
                } else {
                    let message = format!("eth tx did not succeed: txHash {tx}");
                    assert_eq!(
                        logs,
                        Err(RpcError {
                            code: -32000,
                            message
                        })
                    );
                }
                if at == height {
                    let hash = hex_to(tx);
                    let (r, _) = index.receipt(&hash).unwrap().unwrap();
                    let msgs =
                        crate::tx::decode(&block.txs[r.tx_index as usize].bytes)
                            .unwrap();
                    let msg = &msgs[r.msg_index as usize];
                    let json = crate::rpc::transaction_json(msg, 6900, Some(&r));
                    assert_eq!(json, go["transactions"][tx]);
                }
                receipts += 1;
            }
            if at == height {
                here.insert(
                    hex_to::<8>(&text(&receipt["transactionIndex"])),
                    receipt.clone(),
                );
            }
        }
        let here = Value::from_iter(here.into_values());
        assert_eq!(
            ask(&index, "eth_getBlockReceipts", json!(height)).unwrap(),
            here
        );
        assert_eq!(
            ask(&index, "eth_getBlockReceipts", json!(hash)).unwrap(),
            here
        );
        assert_eq!(
            ask(&index, "eth_getBlockReceipts", json!({"blockHash": hash}))
                .unwrap(),
            here
        );
    }
    assert!(receipts >= 20, "{receipts}");
}

/// Cases the mainnet blocks lack, checked against the Go indexer. See
/// `testdata/vectors_test.go`.
#[test]
fn derives_receipts_like_the_go_indexer() {
    let mut raw: Value =
        serde_json::from_str(include_str!("../testdata/go_vectors.json"))
            .unwrap();
    let go = raw["go"].take();
    raw["height"] = 5.into();
    raw["hash"] = "05".into();
    raw["parent"] = "04".into();
    raw["events"] = json!([]);
    let block = block(&raw);
    let (_dir, index) = open(5);
    index.append(std::slice::from_ref(&block)).unwrap();

    let txs: BTreeMap<Hash, _> = block
        .txs
        .iter()
        .flat_map(|tx| crate::tx::decode(&tx.bytes).unwrap())
        .map(|tx| (tx.hash, tx))
        .collect();
    let mut found = 0;
    for want in go.as_array().unwrap() {
        let mut want = want.clone();
        let (included, pending) = (want["rpc"].take(), want["pending"].take());
        want.as_object_mut()
            .unwrap()
            .retain(|k, _| k != "rpc" && k != "pending");
        let want = &want;
        let receipt = index.receipt(&hex_to(&text(&want["hash"]))).unwrap();
        if want.get("index").is_none() {
            assert_eq!(receipt, None, "{want}");
            continue;
        }
        let tx = &txs[&hex_to::<32>(&text(&want["hash"]))];
        let at = receipt.as_ref().map(|(r, _)| r);
        assert_eq!(crate::rpc::transaction_json(tx, 6900, at), included);
        assert_eq!(crate::rpc::transaction_json(tx, 6900, None), pending);
        let r = receipt.unwrap().0;
        let before: i64 = block.txs[..r.tx_index as usize]
            .iter()
            .map(|t| t.gas_used)
            .sum();
        let address =
            |a: Option<Address>| a.map(|a| format!("0x{}", hex::encode(a)));
        let mut got = json!({
            "hash": want["hash"],
            "tx_index": r.tx_index,
            "msg_index": r.msg_index,
            "index": r.index,
            "failed": r.failed,
            "gas_used": r.gas_used,
            "cumulative_in_tx": r.cumulative_gas_used - before as u64,
            "type": r.kind,
        });
        if let Some(from) = address(r.from) {
            got["from"] = from.into();
        }
        if let Some(created) = address(r.created) {
            got["created"] = created.into();
        }
        assert_eq!(got, *want);
        found += 1;
    }
    assert_eq!(found, 7);
}

/// The highest inclusion of a repeated transaction counts, whether the blocks
/// come in one batch or in two, and in either order.
#[test]
fn a_repeated_transaction_keeps_its_highest_receipt() {
    let low = mainnet()
        .0
        .into_iter()
        .find(|b| b.height == 42999607)
        .unwrap();
    let mut high = low.clone();
    (high.height, high.parent_hash, high.hash) =
        (low.height + 1, low.hash, [8; 32]);
    let hash = EvmBlock::derive(&low).unwrap().receipts[0].tx_hash;
    for batches in [
        vec![vec![low.clone(), high.clone()]],
        vec![vec![high.clone(), low.clone(), high.clone()]],
        vec![vec![low.clone()], vec![high.clone()]],
        vec![vec![high.clone()], vec![low.clone()]],
    ] {
        let (_dir, index) = open(low.height);
        for batch in &batches {
            index.append(batch).unwrap();
        }
        assert_eq!(
            index.receipt(&hash).unwrap().unwrap().0.block_number,
            high.height
        );
        assert_eq!(index.coverage().unwrap(), [(low.height, high.height)]);
    }

    // Two blocks for one height in a batch: refused, and nothing is kept.
    let (_dir, index) = open(low.height);
    let mut other = low.clone();
    other.hash = [9; 32];
    assert!(matches!(
        index.append(&[low, other]),
        Err(Error::Conflict(_))
    ));
    assert_eq!(index.coverage().unwrap(), []);
}

#[test]
fn unindexed_heights_are_an_error() {
    let (blocks, _) = mainnet();
    let run: Vec<_> = blocks
        .into_iter()
        .filter(|b| (42999639..42999651).contains(&b.height))
        .collect();
    let (first, last) = (run[0].height, run[11].height);
    let (_dir, index) = open(first);
    let any = Filter::default();
    let not_covered = |r: Result<Vec<Log>>, a, b| match r {
        Err(Error::NotCovered { from, to }) => assert_eq!((from, to), (a, b)),
        other => panic!("{other:?}"),
    };
    not_covered(
        index.logs(&any, None, None, Limits::default(), &go_on),
        first,
        first,
    );

    index.append(&run[..3]).unwrap();
    index.append(&run[5..]).unwrap();
    assert_eq!(
        index.coverage().unwrap(),
        [(first, first + 2), (first + 5, last)]
    );
    not_covered(
        index.logs(&any, Some(first), None, Limits::default(), &go_on),
        first + 3,
        first + 4,
    );
    not_covered(
        index.logs(&any, Some(last), Some(last + 1), Limits::default(), &go_on),
        last + 1,
        last + 1,
    );
    // The unknown hash may be in the gap.
    assert!(matches!(
        index.receipt(&[1; 32]),
        Err(Error::NotCovered { .. })
    ));
    assert!(matches!(
        index.block_logs(&[1; 32], &any, &go_on),
        Err(Error::NotCovered { .. })
    ));

    index.append(&run[3..5]).unwrap();
    assert_eq!(index.receipt(&[1; 32]).unwrap(), None);
    assert_eq!(
        index
            .block_receipts(BlockId::Hash([1; 32]), &go_on)
            .unwrap(),
        None
    );
    assert!(matches!(
        index.block_logs(&[1; 32], &any, &go_on),
        Err(Error::Query(_))
    ));
    let unknown = format!("0x{}", "01".repeat(32));
    let message =
        format!("tx not found: ethereum transaction not found, hash: {unknown}");
    assert_eq!(
        ask(&index, "eth_getTransactionLogs", json!(unknown)),
        Err(RpcError {
            code: -32000,
            message
        })
    );
    // Polling for logs after the newest block finds none yet.
    assert_eq!(
        index
            .logs(&any, Some(last + 1), None, Limits::default(), &go_on)
            .unwrap(),
        []
    );

    let mut other = run[4].clone();
    other.hash = [9; 32];
    assert!(
        matches!(index.append(&[other]), Err(Error::Conflict(h)) if h == run[4].height)
    );
}

#[test]
fn a_search_stops_when_told() {
    let (_dir, index) = open(1);
    index
        .append(&[synthetic(1, &[vec![(1, vec![]); 50]], false)])
        .unwrap();
    let steps = std::cell::Cell::new(0);
    let check = || {
        steps.set(steps.get() + 1);
        if steps.get() > 10 {
            Err(Error::Query("late".into()))
        } else {
            Ok(())
        }
    };
    for addresses in [vec![], vec![[1; 20]]] {
        steps.set(0);
        let filter = Filter {
            addresses,
            topics: vec![],
        };
        let result = index.logs(&filter, None, None, Limits::default(), &check);
        assert!(matches!(result, Err(Error::Query(m)) if m == "late"));
        assert_eq!(steps.get(), 11);
    }
}

#[test]
fn many_addresses_do_not_delay_a_stop() {
    let (_dir, index) = open(1);
    index
        .append(&[synthetic(1, &[vec![(1, vec![])]], false)])
        .unwrap();
    let steps = std::cell::Cell::new(0);
    let check = || {
        steps.set(steps.get() + 1);
        if steps.get() > 3 {
            Err(Error::Query("late".into()))
        } else {
            Ok(())
        }
    };
    let addresses = (0..20_000u32).map(|n| hex_to(&format!("{n:x}"))).collect();
    let filter = Filter {
        addresses,
        topics: vec![],
    };
    assert!(index
        .logs(&filter, None, None, Limits::default(), &check)
        .is_err());
    assert_eq!(steps.get(), 4);
}

#[test]
fn an_index_belongs_to_one_chain() {
    let dir = tempfile::tempdir().unwrap();
    let blocks: Vec<_> = (1..=3)
        .map(|h| synthetic(h, &[vec![(1, vec![2])]], false))
        .collect();
    EvmIndex::open(dir.path(), CHAIN, 1)
        .unwrap()
        .append(&blocks)
        .unwrap();
    let refused = EvmIndex::open(dir.path(), "other-1", 1)
        .err()
        .unwrap()
        .to_string();
    assert!(
        refused.contains("is of chain cataclysm-1, not other-1. Delete it"),
        "{refused}"
    );

    let index = EvmIndex::open(dir.path(), CHAIN, 1).unwrap();
    assert_eq!(index.coverage().unwrap(), [(1, 3)]);
    let mut foreign = synthetic(4, &[], false);
    foreign.chain_id = "other-1".into();
    assert!(matches!(index.append(&[foreign]), Err(Error::Storage(_))));

    // As an older version left it. The old rows must go, not only the coverage.
    index.tables.meta.remove(CHAIN_ID).unwrap();
    drop(index);
    let index = EvmIndex::open(dir.path(), CHAIN, 1).unwrap();
    assert_eq!(index.coverage().unwrap(), []);
    for table in index.tables.all() {
        let rows = usize::from(&**table.name() == "meta");
        assert_eq!(index.db.snapshot().len(table).unwrap(), rows);
    }
    let load = |h: u64| Ok(blocks[h as usize - 1].clone());
    assert_eq!(index.catch_up(&[(1, 3)], 5, load).unwrap(), 3);
    let logs = index.logs(
        &Filter::default(),
        Some(1),
        Some(3),
        Limits::default(),
        &go_on,
    );
    assert_eq!(logs.unwrap().len(), 3);
}

#[test]
fn an_index_the_main_store_does_not_match_is_refused() {
    let blocks: Vec<_> = (1..=9).map(|h| synthetic(h, &[], false)).collect();
    let (_dir, index) = open(1);
    index.verify(&[], |_| Ok(None)).unwrap(); // nothing indexed yet
    index.append(&blocks[..3]).unwrap();
    index.append(&blocks[5..8]).unwrap();
    let same = |h: u64| Ok(blocks.get(h as usize - 1).map(|b| b.hash));
    index.verify(&[(1, 9)], same).unwrap();
    index.verify(&[(1, 4), (6, 8)], same).unwrap();
    // The main store is new, or shorter, or lacks a part.
    for covered in [vec![], vec![(1, 7)], vec![(2, 9)], vec![(1, 3)]] {
        assert!(index.verify(&covered, same).is_err(), "{covered:?}");
    }
    // Same heights, other blocks, in either range.
    for other in [3, 8] {
        let hash = |h| {
            if h == other {
                Ok(Some([9; 32]))
            } else {
                same(h)
            }
        };
        assert!(index.verify(&[(1, 9)], hash).is_err());
    }
}

/// A log as a tree of values, which is how every reply was built before logs
/// were written one by one. The bytes sent must stay the same.
fn log_tree(l: &Log) -> Value {
    let data = |bytes: &[u8]| format!("0x{}", hex::encode(bytes));
    json!({
        "address": data(&l.address),
        "topics": l.topics.iter().map(|t| data(t)).collect::<Vec<_>>(),
        "data": data(&l.data),
        "blockNumber": format!("{:#x}", l.block_number),
        "transactionHash": data(&l.tx_hash),
        "transactionIndex": format!("{:#x}", l.tx_index),
        "blockHash": data(&l.block_hash),
        "logIndex": format!("{:#x}", l.index),
        "removed": l.removed,
    })
}

#[test]
fn logs_are_written_as_a_tree_would_be() {
    for topics in 0..=4 {
        let log = Log {
            address: [1; 20],
            topics: (0..topics).map(|t| [t; 32]).collect(),
            data: vec![0xab; usize::from(topics) * 40],
            block_number: 300,
            tx_hash: [2; 32],
            tx_index: 0,
            block_hash: [3; 32],
            index: 17,
            removed: false,
        };
        let written =
            serde_json::to_string(&crate::rpc::LogJson::from(&log)).unwrap();
        assert_eq!(written, log_tree(&log).to_string());
        assert_eq!(crate::rpc::log_json(&log), log_tree(&log));
    }

    let (blocks, _) = mainnet();
    let (_dir, index) = open(1);
    let write = |method, params| {
        let mut out = String::from("before ");
        let done = crate::rpc::write(
            &index,
            Limits::default(),
            method,
            &params,
            &go_on,
            &mut out,
        );
        done.unwrap().map(|()| out)
    };
    let mut logs = 0;
    for block in &blocks {
        index.append(std::slice::from_ref(block)).unwrap();
        let hash = format!("0x{}", hex::encode(block.hash));
        let found = index
            .block_logs(&block.hash, &Filter::default(), &go_on)
            .unwrap();
        let tree: Value = found.iter().map(log_tree).collect();
        let written =
            write("eth_getLogs", json!([{ "blockHash": hash }])).unwrap();
        assert_eq!(written, format!("before {tree}"));
        // Other methods still go through a tree.
        let receipts =
            ask(&index, "eth_getBlockReceipts", hash.clone().into()).unwrap();
        let written = write("eth_getBlockReceipts", json!([hash])).unwrap();
        assert_eq!(written, format!("before {receipts}"));
        logs += found.len();
    }
    assert!(logs > 20, "{logs} logs show too little");
}

#[test]
fn limits_and_parameters() {
    let (blocks, _) = mainnet();
    let (_dir, index) = open(1);
    let block = blocks.iter().find(|b| b.height == 53049865).unwrap();
    index.append(std::slice::from_ref(block)).unwrap();
    let logs = |blocks, logs, params| {
        call(
            &index,
            Limits { blocks, logs },
            "eth_getLogs",
            &params,
            &go_on,
        )
        .unwrap()
    };
    let error = |code, message: &str| {
        Err(RpcError {
            code,
            message: message.into(),
        })
    };
    assert_eq!(
        logs(10, 23, json!([{}])).unwrap().as_array().unwrap().len(),
        23
    );
    assert_eq!(
        logs(10, 22, json!([{}])),
        error(-32000, "query returned more than 22 results")
    );
    // The first log is already written when the second one is too many.
    let mut out = String::new();
    let limits = Limits {
        blocks: 10,
        logs: 1,
    };
    let params = json!([{}]);
    let refused = crate::rpc::write(
        &index,
        limits,
        "eth_getLogs",
        &params,
        &go_on,
        &mut out,
    );
    let message = "query returned more than 1 results".into();
    assert_eq!(
        refused.unwrap(),
        Err(RpcError {
            code: -32000,
            message
        })
    );
    assert!(out.starts_with("[{"), "{out}");
    assert_eq!(
        logs(10, 9, json!([{"fromBlock": "earliest"}])),
        error(-32000, "maximum [from, to] blocks distance: 10")
    );
    for bad in [
        json!([]),
        json!([{}, 1]),
        json!([{"fromBlock": 5}]),
        json!([{"fromBlock": "0x05"}]),
        json!([{"fromBlock": "0x"}]),
        json!([{"fromBlock": "0xffffffffffffffff"}]),
        json!([{"blockHash": format!("0x{}", "0".repeat(64)), "toBlock": "latest"}]),
        json!([{"address": "0x01"}]),
        json!([{"topics": ["0x01"]}]),
        json!([{"topics": [null, null, null, null, null]}]),
    ] {
        assert_eq!(
            logs(10, 100, bad.clone()).unwrap_err().code,
            -32602,
            "{bad}"
        );
    }
    assert!(
        call(&index, Limits::default(), "eth_chainId", &json!([]), &go_on)
            .is_none()
    );
}

/// Recorded from the public Go node by the lane that writes the node's own
/// Ethereum API, which uses the same function.
#[test]
fn recorded_transactions_have_the_json_of_the_go_node() {
    let raw = include_str!("../testdata/transactions.json");
    let all: Vec<Value> = serde_json::from_str(raw).unwrap();
    assert!(!all.is_empty());
    for case in &all {
        let go = &case["go"];
        let bytes = base64::engine::general_purpose::STANDARD
            .decode(text(&case["bytes"]));
        let tx = crate::tx::decode(&bytes.unwrap()).unwrap().remove(0);
        let quantity = |name: &str| u64::from_be_bytes(hex_to(&text(&go[name])));
        let place = Receipt {
            tx_hash: tx.hash,
            block_number: quantity("blockNumber"),
            block_hash: hex_to(&text(&go["blockHash"])),
            index: quantity("transactionIndex") as u32,
            tx_index: 0,
            msg_index: 0,
            kind: tx.type_id(),
            failed: false,
            gas_used: 0,
            cumulative_gas_used: 0,
            from: None,
            to: tx.to,
            created: None,
            first_log: 0,
            log_count: 0,
        };
        assert_eq!(crate::rpc::transaction_json(&tx, 6900, Some(&place)), *go);
    }
}

/// Builds a block of one non-Ethereum transaction per log group.
fn synthetic(
    height: u64,
    groups: &[Vec<(u8, Vec<u8>)>],
    hide_bloom: bool,
) -> BlockRecord {
    let hash = |h: u64| {
        let mut out = [7; 32];
        out[..8].copy_from_slice(&h.to_be_bytes());
        out
    };
    let attribute = |key: &str, value: String| Attribute {
        key: key.into(),
        value,
        index: true,
    };
    let mut all = Vec::new();
    let txs = groups.iter().enumerate().map(|(i, group)| {
        let logs: Vec<Value> = group
            .iter()
            .map(|(address, topics)| {
                all.push(Log {
                    address: [*address; 20],
                    topics: topics.iter().map(|t| [*t; 32]).collect(),
                    data: vec![],
                    block_number: height,
                    tx_hash: [i as u8; 32],
                    tx_index: 0,
                    block_hash: hash(height),
                    index: all.len() as u64,
                    removed: false,
                });
                let l = all.last().unwrap();
                json!({
                    "address": hex::encode(l.address),
                    "topics": l.topics.iter().map(hex::encode).collect::<Vec<_>>(),
                    "data": null,
                    "block_number": height.to_string(),
                    "tx_hash": hex::encode(l.tx_hash),
                    "block_hash": hex::encode(l.block_hash),
                    "index": l.index.to_string(),
                })
            })
            .collect();
        TxRecord {
            index: i as u32,
            hash: [0; 32],
            bytes: vec![],
            code: 0,
            codespace: String::new(),
            data: vec![],
            log: String::new(),
            info: String::new(),
            gas_wanted: 0,
            gas_used: 0,
            events: vec![Event {
                kind: "eth.evm.v1.EventTxLog".into(),
                attributes: vec![attribute("logs", Value::from(logs).to_string())],
            }],
        }
    });
    let txs = txs.collect();
    let bloom = if hide_bloom {
        Bloom::default()
    } else {
        Bloom::of(&all)
    };
    let mut mode = attribute("mode", "EndBlock".into());
    mode.index = false;
    BlockRecord {
        chain_id: "cataclysm-1".into(),
        height,
        time_unix_nanos: 0,
        hash: hash(height),
        parent_hash: hash(height - 1),
        txs,
        block_events: vec![Event {
            kind: "eth.evm.v1.EventBlockBloom".into(),
            attributes: vec![
                attribute("bloom", format!("\"{}\"", hex::encode(bloom.0))),
                mode,
            ],
        }],
    }
}

#[test]
fn survives_a_restart() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("evm");
    let block = synthetic(3, &[vec![(1, vec![2])]], false);
    EvmIndex::open(&path, CHAIN, 3)
        .unwrap()
        .append(&[block])
        .unwrap();
    let index = EvmIndex::open(&path, CHAIN, 3).unwrap();
    assert_eq!(index.coverage().unwrap(), [(3, 3)]);
    assert_eq!(
        index
            .logs(&Filter::default(), None, None, Limits::default(), &go_on)
            .unwrap()
            .len(),
        1
    );
}

#[test]
fn catches_up_from_another_store_newest_first() {
    let blocks: Vec<_> = (1..=30).map(|h| synthetic(h, &[], false)).collect();
    let load = |h: u64| Ok(blocks[h as usize - 1].clone());
    let (_dir, index) = open(3);
    let covered = [(1, 10), (14, 25)];
    let mut seen = vec![];
    while index.catch_up(&covered, 5, load).unwrap() > 0 {
        seen.push(index.coverage().unwrap());
    }
    assert_eq!(seen[0], [(21, 25)]);
    assert_eq!(seen[1], [(16, 25)]);
    assert_eq!(seen.last().unwrap(), &[(3, 10), (14, 25)]);
    // New blocks come before old gaps.
    assert_eq!(index.catch_up(&[(1, 27)], 5, load).unwrap(), 2);
    assert_eq!(index.catch_up(&[(1, 27)], 5, load).unwrap(), 3);
    assert_eq!(index.coverage().unwrap(), [(3, 27)]);
}

#[test]
fn a_block_that_does_not_parse_hides_no_other() {
    let mut blocks: Vec<_> = (1..=30)
        .map(|h| synthetic(h, &[vec![(1, vec![])]], false))
        .collect();
    for height in [12, 30] {
        blocks[height - 1].txs[0].events[0].attributes[0].value =
            "not JSON".into();
    }
    let load = |h: u64| Ok(blocks[h as usize - 1].clone());
    let (_dir, index) = open(1);
    while index.catch_up(&[(1, 30)], 7, load).unwrap() > 0 {}
    assert_eq!(index.skipped(), [12, 30]);
    assert_eq!(index.coverage().unwrap(), [(1, 11), (13, 29)]);
    let logs = |from, to| {
        index.logs(
            &Filter::default(),
            Some(from),
            Some(to),
            Limits::default(),
            &go_on,
        )
    };
    assert_eq!(logs(1, 11).unwrap().len(), 11);
    assert!(matches!(
        logs(1, 20),
        Err(Error::NotCovered { from: 12, to: 12 })
    ));
}

/// A wallet polls for a hash until it is included, so a skipped block may not
/// turn every unknown hash into an error, only those it holds.
#[test]
fn a_skipped_block_hides_only_its_own_hashes() {
    let run: Vec<_> = mainnet()
        .0
        .into_iter()
        .filter(|b| (42999639..42999651).contains(&b.height))
        .collect();
    let (first, last) = (run[0].height, run[11].height);
    // This block has included transactions and ones refused for their nonce,
    // of which some are in no later block of the run.
    let bad = run.iter().find(|b| b.height == 42999640).unwrap();
    let held = receipt_hashes(bad);
    assert_eq!(held.len(), 2);
    let refused: Vec<Hash> = bad
        .txs
        .iter()
        .filter(|tx| tx.code != 0)
        .flat_map(|tx| crate::tx::decode(&tx.bytes).unwrap())
        .map(|tx| tx.hash)
        .collect();
    assert_eq!(refused.len(), 6);

    let load = |h: u64| {
        let mut block = run[(h - first) as usize].clone();
        if h == bad.height {
            let log = block.txs.iter_mut().flat_map(|tx| &mut tx.events);
            log.filter(|e| e.kind.ends_with("EventTxLog"))
                .for_each(|e| e.attributes[0].value = "not JSON".into());
        }
        Ok(block)
    };
    let (_dir, index) = open(first);
    index.catch_up(&[(first, last)], 4, load).unwrap();
    // Older heights are still to come, so any unknown hash is an error.
    assert!(matches!(
        index.receipt(&[1; 32]),
        Err(Error::NotCovered { .. })
    ));
    while index.catch_up(&[(first, last)], 4, load).unwrap() > 0 {}
    assert_eq!(index.skipped(), [bad.height]);

    let hidden = |h: u64| move |e: Error| matches!(e, Error::NotCovered { from, to } if (from, to) == (h, h));
    for hash in &held {
        assert!(index.receipt(hash).is_err_and(hidden(bad.height)));
    }
    assert!(index
        .block_receipts(BlockId::Hash(bad.hash), &go_on)
        .is_err_and(hidden(bad.height)));
    assert_eq!(index.receipt(&[1; 32]).unwrap(), None);
    assert_eq!(
        index
            .block_receipts(BlockId::Hash([1; 32]), &go_on)
            .unwrap(),
        None
    );
    // Go has no receipt for a refused transaction, unless a later block
    // includes it.
    for hash in &refused {
        let found = index.receipt(hash).unwrap();
        assert!(found.is_none_or(|(r, _)| r.block_number > bad.height));
    }
}

const CHILD: &str = "NIBIRU_SEARCH_EVM_TEST_CHILD";

/// Runs only as the child process of `survives_kill`.
#[test]
fn append_until_killed() {
    use std::io::Write;
    let Ok(path) = std::env::var(CHILD) else {
        return;
    };
    let index = EvmIndex::open(path, CHAIN, 1).unwrap();
    let from = index.coverage().unwrap().last().map_or(1, |r| r.1 + 1);
    for h in (from..).step_by(2) {
        let blocks =
            [h, h + 1].map(|h| synthetic(h, &[vec![(1, vec![2]); 3]], false));
        index.append(&blocks).unwrap();
        // Written directly, because the test harness captures `println!`.
        writeln!(std::io::stdout(), "\ncommitted {}", h + 1).unwrap();
    }
}

#[test]
fn survives_kill() {
    use std::io::{BufRead, BufReader};
    use std::process::{Command, Stdio};
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("evm");
    for round in 0..4 {
        let mut child = Command::new(std::env::current_exe().unwrap())
            .args(["--exact", "index::tests::append_until_killed"])
            .env(CHILD, &path)
            .stdout(Stdio::piped())
            .spawn()
            .unwrap();
        // The kill lands somewhere inside a later append.
        let mut committed = BufReader::new(child.stdout.take().unwrap())
            .lines()
            .map_while(|line| line.ok())
            .filter_map(|line| {
                line.strip_prefix("committed ")?.parse::<u64>().ok()
            });
        let mut kept = committed.nth(10 + 5 * round).unwrap();
        std::thread::sleep(std::time::Duration::from_micros(700 * round as u64));
        child.kill().unwrap();
        child.wait().unwrap();
        kept = committed.last().unwrap_or(kept);

        let index = EvmIndex::open(&path, CHAIN, 1).unwrap();
        let coverage = index.coverage().unwrap();
        let top = coverage[0].1;
        // One more append may have reached the disk before it was reported.
        assert!(
            coverage == [(1, top)] && (kept..=kept + 2).contains(&top),
            "{coverage:?} {kept}"
        );
        assert_eq!(top % 2, 0, "half of an append is visible");
        let filter = Filter {
            addresses: vec![[1; 20]],
            topics: vec![vec![[2; 32]]],
        };
        let logs = index
            .logs(&filter, Some(1), Some(top), Limits::default(), &go_on)
            .unwrap();
        assert_eq!(logs.len() as u64, 3 * top);
        // Nothing of a lost append is left behind either.
        let reader = index.read();
        assert!(reader
            .get(&index.tables.blocks, &(top + 1).to_be_bytes())
            .unwrap()
            .is_none());
        let after = key(&[], (top + 1, 0));
        assert!(reader
            .range(&index.tables.logs, after, vec![0xff; 12])
            .next()
            .is_none());
    }
}

/// Runs only as the child process of `a_refilled_index_survives_a_kill`.
#[test]
fn refill_until_killed() {
    use std::io::Write;
    let Ok(path) = std::env::var(REFILL) else {
        return;
    };
    let index = EvmIndex::open(path, CHAIN, 1).unwrap();
    assert_eq!(index.coverage().unwrap(), []);
    let load = |h| Ok(synthetic(h, &[vec![(2, vec![h as u8])]], false));
    while index.catch_up(&[(1, 60)], 7, load).unwrap() > 0 {}
    writeln!(std::io::stdout(), "\nfilled").unwrap();
    std::thread::sleep(std::time::Duration::from_secs(60));
}

const REFILL: &str = "NIBIRU_SEARCH_EVM_TEST_REFILL";

/// Emptying a table stays in the journal, so a restart does it again. It may not
/// take the rows with it that were written afterwards.
#[test]
fn a_refilled_index_survives_a_kill() {
    use std::io::{BufRead, BufReader};
    use std::process::{Command, Stdio};
    let dir = tempfile::tempdir().unwrap();
    let old = EvmIndex::open(dir.path(), CHAIN, 1).unwrap();
    let blocks: Vec<_> = (1..=90)
        .map(|h| synthetic(h, &[vec![(1, vec![1])]], false))
        .collect();
    old.append(&blocks).unwrap();
    old.tables.meta.remove(CHAIN_ID).unwrap();
    drop(old);
    let mut child = Command::new(std::env::current_exe().unwrap())
        .args(["--exact", "index::tests::refill_until_killed"])
        .env(REFILL, dir.path())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();
    let lines = BufReader::new(child.stdout.take().unwrap()).lines();
    let filled = lines
        .map_while(|line| line.ok())
        .any(|line| line == "filled");
    child.kill().unwrap();
    child.wait().unwrap();
    assert!(filled);

    let index = EvmIndex::open(dir.path(), CHAIN, 1).unwrap();
    assert_eq!(index.coverage().unwrap(), [(1, 60)]);
    let logs = index.logs(
        &Filter::default(),
        Some(1),
        Some(60),
        Limits::default(),
        &go_on,
    );
    let want: Vec<_> = (1..=60u8).map(|h| ([2; 20], vec![[h; 32]])).collect();
    let got: Vec<_> = logs
        .unwrap()
        .into_iter()
        .map(|l| (l.address, l.topics))
        .collect();
    assert_eq!(got, want);
    // One row for each log, its address and its topic: nothing old came back.
    let view = index.db.snapshot();
    assert_eq!(
        (
            view.len(&index.tables.logs).unwrap(),
            view.len(&index.tables.terms).unwrap()
        ),
        (60, 120)
    );
}

proptest! {
    #![proptest_config(ProptestConfig::with_cases(48))]

    /// The index finds what Go's scan over every block finds.
    #[test]
    fn logs_equal_a_full_scan(
        blocks in prop::collection::vec(
            (
                prop::collection::vec(
                    prop::collection::vec((0u8..4, prop::collection::vec(0u8..3, 0..=4)), 0..4),
                    0..3,
                ),
                prop::bool::weighted(0.15),
            ),
            1..12,
        ),
        queries in prop::collection::vec(
            (
                prop::collection::vec(0u8..5, 0..3),
                prop::collection::vec(prop::collection::vec(0u8..4, 0..3), 0..=4),
                1u64..14,
                1u64..14,
            ),
            12,
        ),
    ) {
        let blocks: Vec<_> =
            (1..).zip(&blocks).map(|(h, (groups, hide))| synthetic(h, groups, *hide)).collect();
        let head = blocks.len() as u64;
        let (_dir, index) = open(1);
        index.append(&blocks).unwrap();
        for (addresses, topics, from, to) in queries {
            let filter = Filter {
                addresses: addresses.iter().map(|a| [*a; 20]).collect(),
                topics: topics.iter().map(|any| any.iter().map(|t| [*t; 32]).collect()).collect(),
            };
            let (from, to) = (from.min(head), to.min(head));
            let mut want = Vec::new();
            for block in blocks.iter().filter(|b| from <= b.height && b.height <= to) {
                let evm = EvmBlock::derive(block).unwrap();
                if filter.may_match(&evm.bloom) {
                    want.extend(evm.logs.into_iter().filter(|l| filter.matches(l)));
                }
            }
            let got = index.logs(&filter, Some(from), Some(to), Limits::default(), &go_on).unwrap();
            prop_assert_eq!(got, want);
        }
    }
}
