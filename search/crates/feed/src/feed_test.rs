use crate::decode::{decode_block, decode_header, Block, Header};
use crate::hash::{merkle_root, sha256};
use crate::{Options, RpcSource, MAX_RUN};
use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_search_types::{BlockRecord, BlockSource, Error};
use serde_json::{json, Value};
use std::collections::{BTreeMap, HashMap};
use std::io::{BufRead, BufReader, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};
use tungstenite::Message;

// Real responses from rpc.archive.nibiru.fi. Only commit signatures were
// removed from the blocks.
macro_rules! fixture {
    ($name:literal) => {
        serde_json::from_str::<Value>(include_str!(concat!(
            "../fixtures/",
            $name,
            ".json"
        )))
        .unwrap()
    };
}

fn old_block() -> (Value, Value, Value) {
    (
        fixture!("2.block"),
        fixture!("2.results"),
        fixture!("3.block"),
    )
}

fn new_block() -> (Value, Value, Value) {
    (
        fixture!("52553460.block"),
        fixture!("52553460.results"),
        fixture!("52553461.block"),
    )
}

fn parse(
    block: &Value,
    results: &Value,
    height: u64,
    base64: bool,
) -> Result<Block, Error> {
    let block = serde_json::from_value(block.clone()).unwrap();
    decode_block(
        block,
        serde_json::from_value(results.clone()).unwrap(),
        height,
        base64,
    )
}

fn parse_header(block: &Value, height: u64) -> Header {
    decode_header(serde_json::from_value(block.clone()).unwrap(), height)
        .unwrap()
}

fn message(error: Error) -> String {
    error.to_string()
}

#[test]
fn reads_a_block_stored_before_app_hashes() {
    let (block, results, next) = old_block();
    let decoded = parse(&block, &results, 2, false).unwrap();
    assert_eq!(decoded.app_hash, None);
    let record = decoded.link(&parse_header(&next, 3)).unwrap();
    assert_eq!(
        (record.chain_id.as_str(), record.height),
        ("cataclysm-1", 2)
    );
    assert_eq!(record.time_unix_nanos, 1_699_576_845_005_153_327);
    assert_eq!(
        hex::encode_upper(record.hash),
        block["block_id"]["hash"].as_str().unwrap()
    );
    assert_eq!(record.txs.len(), 1);
    assert_eq!(record.txs[0].hash, sha256(&record.txs[0].bytes));
    assert_eq!(
        record.txs[0].gas_used.to_string(),
        results["txs_results"][0]["gas_used"].as_str().unwrap()
    );
    let raw = results["finalize_block_events"].as_array().unwrap();
    assert_eq!(record.block_events.len(), raw.len());
    for (event, raw) in record.block_events.iter().zip(raw) {
        assert_eq!(event.kind, raw["type"]);
        for (attribute, raw) in event
            .attributes
            .iter()
            .zip(raw["attributes"].as_array().unwrap())
        {
            assert_eq!(attribute.key, raw["key"]);
            assert_eq!(attribute.value, raw["value"]);
            assert_eq!(attribute.index, raw["index"]);
        }
    }
}

#[test]
fn reads_a_block_with_an_app_hash_and_a_failed_transaction() {
    let (block, results, next) = new_block();
    let decoded = parse(&block, &results, 52553460, false).unwrap();
    assert!(decoded.app_hash.is_some());
    let record = decoded.link(&parse_header(&next, 52553461)).unwrap();
    assert_eq!(
        record.txs.iter().map(|tx| tx.code).collect::<Vec<_>>(),
        [0, 0, 0, 15]
    );
    assert_eq!(
        record.txs.iter().map(|tx| tx.index).collect::<Vec<_>>(),
        [0, 1, 2, 3]
    );
    assert!(!record.txs[3].codespace.is_empty());
}

#[test]
fn old_node_formats_give_the_same_record() {
    let (block, mut results, next) = old_block();
    let next = parse_header(&next, 3);
    // This block has only BeginBlock events, so relabel the last one.
    let last = results["finalize_block_events"]
        .as_array_mut()
        .unwrap()
        .last_mut()
        .unwrap();
    last["attributes"]
        .as_array_mut()
        .unwrap()
        .last_mut()
        .unwrap()["value"] = "EndBlock".into();
    let expected = parse(&block, &results, 2, false)
        .unwrap()
        .link(&next)
        .unwrap();

    // 0.37 splits the block events and has no `mode` attribute.
    let mut split = results.clone();
    let events = split
        .as_object_mut()
        .unwrap()
        .remove("finalize_block_events")
        .unwrap();
    let (mut begin, mut end) = (Vec::new(), Vec::new());
    for mut event in events.as_array().unwrap().iter().cloned() {
        let mode = event["attributes"].as_array_mut().unwrap().pop().unwrap();
        assert_eq!(mode["key"], "mode");
        if mode["value"] == "BeginBlock" {
            &mut begin
        } else {
            &mut end
        }
        .push(event);
    }
    assert!(!begin.is_empty() && !end.is_empty());
    split["begin_block_events"] = begin.into();
    split["end_block_events"] = end.into();
    let record = parse(&block, &split, 2, false)
        .unwrap()
        .link(&next)
        .unwrap();
    assert_eq!(record, expected);

    // 0.34 also sends keys and values as base64, and null for an empty one.
    fn encode(value: &mut Value) {
        match value {
            Value::Object(map) => {
                for (name, value) in map {
                    match value {
                        Value::String(s) if name == "key" || name == "value" => {
                            *value = match s.as_str() {
                                "" => Value::Null,
                                s => STANDARD.encode(s).into(),
                            }
                        }
                        other => encode(other),
                    }
                }
            }
            Value::Array(list) => list.iter_mut().for_each(encode),
            _ => {}
        }
    }
    encode(&mut split);
    let record = parse(&block, &split, 2, true).unwrap().link(&next).unwrap();
    assert_eq!(record, expected);
}

#[test]
fn rejects_data_that_the_next_header_does_not_commit_to() {
    let (block, results, next) = new_block();
    let height = 52553460;
    let header = parse_header(&next, height + 1);
    let link = |results: &Value, header: &Header| {
        parse(&block, results, height, false)
            .and_then(|b| b.link(header))
            .map(|_| ())
            .unwrap_err()
    };

    let mut changed = results.clone();
    changed["txs_results"][3]["code"] = 0.into();
    assert!(message(link(&changed, &header)).contains("results do not match"));

    changed = results.clone();
    changed["txs_results"].as_array_mut().unwrap().pop();
    assert!(message(link(&changed, &header))
        .contains("4 transactions but 3 results"));

    changed = results.clone();
    changed["app_hash"] = STANDARD.encode([7; 32]).into();
    assert!(message(link(&changed, &header)).contains("app hash"));

    let mut other = header.clone();
    other.parent_hash = [1; 32];
    assert!(matches!(link(&results, &other), Error::Conflict(h) if h == height));

    let mut swapped = block.clone();
    swapped["block"]["data"]["txs"]
        .as_array_mut()
        .unwrap()
        .swap(0, 1);
    let error = parse(&swapped, &results, height, false).unwrap_err();
    assert!(message(error).contains("transactions do not match"));

    let error = parse(&block, &results, height + 1, false).unwrap_err();
    assert!(message(error).contains("another height"));
}

/// A chain whose hashes are right, served by a small HTTP and WebSocket node.
fn block_json(height: u64, fork: &str) -> (Value, Value) {
    let id = |h: u64| match h {
        0 => String::new(),
        h => hex::encode_upper(sha256(format!("{fork}{h}").as_bytes())),
    };
    let app = |h: u64| sha256(format!("app{h}").as_bytes());
    let txs = |h: u64| -> Vec<Vec<u8>> {
        (0..h % 3)
            .map(|i| format!("tx {h} {i}").into_bytes())
            .collect()
    };
    // Code 0, no data, gas 200 wanted and 100 used.
    let results_hash =
        merkle_root(&vec![
            vec![0x28, 0xc8, 0x01, 0x30, 0x64];
            if height > 1 { txs(height - 1).len() } else { 0 }
        ]);
    let bodies = txs(height);
    let leaves: Vec<_> = bodies.iter().map(|tx| sha256(tx).to_vec()).collect();
    let block = json!({
        "block_id": {"hash": id(height)},
        "block": {
            "header": {
                "chain_id": "test-1",
                "height": height.to_string(),
                "time": "2026-12-23T07:00:00.5Z",
                "last_block_id": {"hash": id(height - 1)},
                "data_hash": hex::encode_upper(merkle_root(&leaves)),
                "app_hash": hex::encode_upper(app(height - 1)),
                "last_results_hash": hex::encode_upper(results_hash),
            },
            "data": {"txs": bodies.iter().map(|tx| STANDARD.encode(tx)).collect::<Vec<_>>()},
        },
    });
    let event = json!({"type": "t", "attributes": [{"key": "h", "value": height.to_string(), "index": true}]});
    let result = json!({"code": 0, "data": null, "log": "", "info": "", "gas_wanted": "200",
        "gas_used": "100", "events": [event], "codespace": ""});
    let results = json!({
        "height": height.to_string(),
        // HTTP sends null for a block without transactions.
        "txs_results": if bodies.is_empty() { Value::Null } else { vec![result; bodies.len()].into() },
        "finalize_block_events": [event],
        "app_hash": STANDARD.encode(app(height)),
    });
    (block, results)
}

fn frame(height: u64, fork: &str) -> Message {
    let (block, results) = block_json(height, fork);
    let mut finalize = json!({
        "events": results["finalize_block_events"],
        "app_hash": results["app_hash"],
    });
    // The WebSocket omits the field instead.
    if !results["txs_results"].is_null() {
        finalize["tx_results"] = results["txs_results"].clone();
    }
    let value = json!({"block": block["block"], "block_id": block["block_id"],
        "result_finalize_block": finalize});
    let data = json!({"type": "tendermint/event/NewBlock", "value": value});
    let frame = json!({"jsonrpc": "2.0", "id": 1,
        "result": {"query": "tm.event='NewBlock'", "data": data, "events": {}}});
    Message::text(frame.to_string())
}

#[derive(Default)]
struct Node {
    tip: AtomicU64,
    /// Replies to give before the real one, by path.
    faults: Mutex<HashMap<String, Vec<(u16, String)>>>,
    requests: Mutex<BTreeMap<String, usize>>,
    active: AtomicUsize,
    most_active: AtomicUsize,
    /// Frames for each WebSocket connection. It closes after its last frame
    /// unless `hold` is set.
    sessions: Mutex<Vec<Vec<Message>>>,
    hold: bool,
}

impl Node {
    fn fault(&self, path: &str, times: usize, status: u16, body: &str) {
        let list = vec![(status, body.to_string()); times];
        self.faults.lock().unwrap().insert(path.into(), list);
    }

    fn requests(&self, path: &str) -> usize {
        self.requests
            .lock()
            .unwrap()
            .get(path)
            .copied()
            .unwrap_or(0)
    }

    fn start(self) -> (Arc<Self>, String) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        let node = Arc::new(self);
        let server = node.clone();
        std::thread::spawn(move || {
            for stream in listener.incoming() {
                let node = server.clone();
                std::thread::spawn(move || node.serve(stream.unwrap()));
            }
        });
        (node, url)
    }

    fn serve(&self, stream: TcpStream) {
        let mut start = [0; 14];
        while stream.peek(&mut start).unwrap_or(0) == start.len() {
            if &start == b"GET /websocket" {
                return self.serve_socket(stream);
            }
            let mut reader = BufReader::new(&stream);
            let mut request = String::new();
            reader.read_line(&mut request).unwrap();
            let mut line = String::new();
            while reader.read_line(&mut line).unwrap() > 2 {
                line.clear();
            }
            let path = request.split(' ').nth(1).unwrap().to_string();
            let active = self.active.fetch_add(1, Ordering::SeqCst) + 1;
            self.most_active.fetch_max(active, Ordering::SeqCst);
            std::thread::sleep(Duration::from_millis(2));
            let (status, body) = self.reply(&path);
            self.active.fetch_sub(1, Ordering::SeqCst);
            // One write, or delayed acknowledgements add 40 ms per reply.
            let length = body.len();
            let reply = format!(
                "HTTP/1.1 {status} X\r\ncontent-length: {length}\r\n\r\n{body}"
            );
            (&stream).write_all(reply.as_bytes()).unwrap();
        }
    }

    fn reply(&self, path: &str) -> (u16, String) {
        *self
            .requests
            .lock()
            .unwrap()
            .entry(path.into())
            .or_default() += 1;
        if let Some(fault) =
            self.faults.lock().unwrap().get_mut(path).and_then(Vec::pop)
        {
            return fault;
        }
        let tip = self.tip.load(Ordering::SeqCst);
        let result = if path == "/status" {
            json!({"node_info": {"network": "test-1", "version": "0.38.27"},
                "sync_info": {"latest_block_height": tip.to_string()}})
        } else {
            let height: u64 = path.split('=').nth(1).unwrap().parse().unwrap();
            assert!(height <= tip, "asked for {height} above {tip}");
            let (block, results) = block_json(height, "");
            if path.starts_with("/block_results") {
                results
            } else {
                block
            }
        };
        (
            200,
            json!({"jsonrpc": "2.0", "id": -1, "result": result}).to_string(),
        )
    }

    fn serve_socket(&self, stream: TcpStream) {
        let mut ws = tungstenite::accept(stream).unwrap();
        assert!(ws
            .read()
            .unwrap()
            .to_text()
            .unwrap()
            .contains("tm.event='NewBlock'"));
        ws.send(Message::text(r#"{"jsonrpc":"2.0","id":1,"result":{}}"#))
            .unwrap();
        let frames = {
            let mut sessions = self.sessions.lock().unwrap();
            if sessions.is_empty() {
                Vec::new()
            } else {
                sessions.remove(0)
            }
        };
        for frame in frames {
            ws.send(frame).unwrap();
        }
        if self.hold {
            while ws.read().is_ok() {}
        }
    }
}

fn node(tip: u64) -> Node {
    Node {
        tip: tip.into(),
        ..Default::default()
    }
}

fn options() -> Options {
    Options {
        backoff: Duration::from_millis(1),
        poll: Duration::from_millis(50),
        ..Default::default()
    }
}

fn expected(height: u64) -> BlockRecord {
    let (block, results) = block_json(height, "");
    let next = parse_header(&block_json(height + 1, "").0, height + 1);
    parse(&block, &results, height, false)
        .unwrap()
        .link(&next)
        .unwrap()
}

fn assert_run(run: &[BlockRecord], from: u64, to: u64) {
    assert_eq!(run, (from..=to).map(expected).collect::<Vec<_>>());
}

fn until(what: &str, mut ready: impl FnMut() -> bool) {
    let start = Instant::now();
    while !ready() {
        assert!(
            start.elapsed() < Duration::from_secs(10),
            "timed out: {what}"
        );
        std::thread::sleep(Duration::from_millis(5));
    }
}

#[test]
fn publishes_only_below_the_tip() {
    let (node, url) = node(10).start();
    let mut source = RpcSource::connect(&url, options()).unwrap();
    assert_eq!(source.chain_id(), "test-1");
    assert_eq!(source.latest().unwrap(), 9);
    assert_run(&source.fetch(1, 100).unwrap(), 1, 9);
    assert!(source.fetch(10, 5).unwrap().is_empty());
    assert!(source.fetch(50, 5).unwrap().is_empty());
    assert!(source.fetch(3, 0).unwrap().is_empty());
    assert!(source.fetch(0, 1).is_err());
    node.tip.store(12, Ordering::SeqCst);
    assert_run(&source.fetch(10, 5).unwrap(), 10, 11);
}

#[test]
fn bounds_run_length_and_concurrency() {
    let (node, url) = node(1000).start();
    let mut source = RpcSource::connect(
        &url,
        Options {
            concurrency: 3,
            ..options()
        },
    )
    .unwrap();
    assert_run(
        &source.fetch(100, usize::MAX).unwrap(),
        100,
        99 + MAX_RUN as u64,
    );
    let most = node.most_active.load(Ordering::SeqCst);
    assert!((2..=3).contains(&most), "{most} requests at once");
}

#[test]
fn retries_until_a_height_is_served() {
    let (node, url) = node(10).start();
    node.fault("/block?height=4", 2, 503, "<html>busy</html>");
    node.fault("/block_results?height=5", 1, 500,
        r#"{"error":{"message":"Internal error","data":"height 5 must be less than or equal to the current blockchain height 4"}}"#);
    node.fault(
        "/block?height=6",
        1,
        200,
        r#"{"result":{"block_id":{"hash":""},"block":null}}"#,
    );
    node.fault(
        "/block_results?height=7",
        1,
        200,
        r#"{"result":{"height":"7","txs_re"#,
    );
    let mut source = RpcSource::connect(&url, options()).unwrap();
    assert_run(&source.fetch(3, 6).unwrap(), 3, 8);
    assert_eq!(node.requests("/block?height=4"), 3);
}

#[test]
fn returns_the_blocks_before_a_failure_and_then_the_failure() {
    let (node, url) = node(10).start();
    node.fault("/block_results?height=6", 100, 500,
        r#"{"error":{"message":"Internal error","data":"height 6 is not available, lowest height is 8"}}"#);
    let mut source = RpcSource::connect(
        &url,
        Options {
            concurrency: 1,
            ..options()
        },
    )
    .unwrap();
    assert_run(&source.fetch(2, 8).unwrap(), 2, 4);
    assert_eq!(
        node.requests("/block_results?height=6"),
        1,
        "a pruned height is not retried"
    );
    assert!(
        message(source.fetch(5, 3).unwrap_err()).contains("lowest height is 8")
    );

    node.fault("/block?height=9", 100, 502, "bad gateway");
    assert!(message(source.fetch(8, 1).unwrap_err()).contains("5 attempts"));
}

#[test]
fn reports_a_block_that_the_next_one_does_not_link_to() {
    let (node, url) = node(10).start();
    let fork = json!({"result": block_json(5, "fork").0}).to_string();
    node.fault("/block?height=5", 1, 200, &fork);
    let mut source = RpcSource::connect(&url, options()).unwrap();
    assert!(matches!(source.fetch(5, 1), Err(Error::Conflict(5))));
    assert_run(&source.fetch(5, 1).unwrap(), 5, 5);
}

#[test]
fn follows_through_dropped_and_repeated_events_and_reconnects() {
    let mut setup = node(10);
    setup.sessions = Mutex::new(vec![
        [11, 12, 12, 14].map(|h| frame(h, "")).into(),
        [17, 16, 18].map(|h| frame(h, "")).into(),
    ]);
    let (node, url) = setup.start();
    let mut source = RpcSource::connect(&url, options()).unwrap();
    // The node already has these; the feed learns of them from events.
    node.tip.store(18, Ordering::SeqCst);
    source.follow().unwrap();
    source.follow().unwrap();
    until("both sessions", || source.live_status().blocks == 7);
    assert_eq!(source.wait(17, Duration::from_secs(5)).unwrap(), 17);
    assert_run(&source.fetch(10, 100).unwrap(), 10, 17);
    for height in [11, 12, 14, 16, 17] {
        assert_eq!(
            node.requests(&format!("/block?height={height}")),
            0,
            "{height}"
        );
    }
    for height in [10, 13, 15] {
        assert_eq!(
            node.requests(&format!("/block?height={height}")),
            1,
            "{height}"
        );
    }
    assert!(source.live_status().connects >= 2);
}

#[test]
fn a_wrong_event_is_replaced_over_http() {
    let mut setup = node(10);
    setup.hold = true;
    setup.sessions = Mutex::new(vec![vec![frame(11, "fork"), frame(12, "")]]);
    let (node, url) = setup.start();
    let mut source = RpcSource::connect(&url, options()).unwrap();
    node.tip.store(12, Ordering::SeqCst);
    source.follow().unwrap();
    until("events", || source.live_status().blocks == 2);
    assert!(matches!(source.fetch(11, 1), Err(Error::Conflict(11))));
    assert_run(&source.fetch(11, 1).unwrap(), 11, 11);
}

#[test]
fn a_silent_connection_neither_stalls_waiting_nor_stays() {
    let mut setup = node(10);
    setup.hold = true;
    let (node, url) = setup.start();
    let silence = Duration::from_millis(100);
    let mut source = RpcSource::connect(
        &url,
        Options {
            silence,
            ..options()
        },
    )
    .unwrap();
    source.follow().unwrap();
    assert_eq!(source.wait(10, Duration::from_millis(120)).unwrap(), 9);
    node.tip.store(12, Ordering::SeqCst);
    assert_eq!(source.wait(11, Duration::from_secs(5)).unwrap(), 11);
    assert_run(&source.fetch(10, 10).unwrap(), 10, 11);
    until("a second connection", || source.live_status().connects >= 2);
    assert!(source
        .live_status()
        .last_error
        .unwrap()
        .contains("no block for"));
}

#[test]
fn rejects_another_chain() {
    let (node, url) = node(10).start();
    let mut source = RpcSource::connect(&url, options()).unwrap();
    let mut block = block_json(5, "").0;
    block["block"]["header"]["chain_id"] = "other".into();
    node.fault(
        "/block?height=5",
        1,
        200,
        &json!({"result": block}).to_string(),
    );
    assert!(message(source.fetch(5, 1).unwrap_err()).contains("another chain"));
}
