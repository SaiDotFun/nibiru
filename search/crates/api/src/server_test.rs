use std::path::Path;
use std::sync::atomic::AtomicUsize;

use nibiru_search_evm::EvmIndex;
use nibiru_search_store::{Fjall, Store};
use nibiru_search_types::{
    Attribute, BlockRecord, Event, SearchStore, TxRecord,
};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;

use super::*;
use crate::json::{self, TxProof};
use crate::{Node, Progress};

fn event(kind: &str, attributes: &[(&str, &str, bool)]) -> Event {
    let attribute = |&(key, value, index): &(&str, &str, bool)| Attribute {
        key: key.into(),
        value: value.into(),
        index,
    };
    Event {
        kind: kind.into(),
        attributes: attributes.iter().map(attribute).collect(),
    }
}

fn tx(index: u32, bytes: &str, events: Vec<Event>) -> TxRecord {
    use sha2::Digest;
    TxRecord {
        index,
        hash: sha2::Sha256::digest(bytes).into(),
        bytes: bytes.into(),
        code: 0,
        codespace: String::new(),
        data: vec![],
        log: "<a & b>\u{2028}".into(),
        info: String::new(),
        gas_wanted: -1,
        gas_used: i64::MAX,
        events,
    }
}

/// Heights 1 to 4. "again" is included at heights 1 and 3.
fn blocks() -> Vec<BlockRecord> {
    let send = |n: &str| {
        event(
            "bank.v1.Send",
            &[("amount", n, true), ("note", "hidden", false)],
        )
    };
    let begin =
        event("tick", &[("n", "1", true), ("mode", "BeginBlock", false)]);
    let end = event("tick", &[("n", "2", true), ("mode", "EndBlock", false)]);
    let plain = event("tick", &[("n", "3", true)]);
    (1..=4)
        .map(|height: u64| BlockRecord {
            chain_id: "test-1".into(),
            height,
            time_unix_nanos: 0,
            hash: [height as u8; 32],
            parent_hash: [height as u8 - 1; 32],
            txs: match height {
                1 | 3 => vec![
                    tx(0, "again", vec![send("5")]),
                    tx(1, &format!("t{height}"), vec![]),
                ],
                _ => vec![],
            },
            // The end event comes first to show that phases set the order.
            block_events: vec![end.clone(), begin.clone(), plain.clone()],
        })
        .collect()
}

const FAST: Limits = Limits {
    connections: 16,
    searches: 2,
    search_time: Duration::from_secs(5),
    reply_time: Duration::from_secs(10),
    reply_bytes: 12 << 20,
};

async fn start(
    dir: &Path,
    blocks: &[BlockRecord],
    limits: Limits,
    node: &str,
) -> u16 {
    listen(server(dir, blocks, blocks, limits, node)).await
}

async fn listen(server: Arc<Server<Fjall>>) -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let port = listener.local_addr().unwrap().port();
    tokio::spawn(server.serve(listener));
    port
}

fn server(
    dir: &Path,
    blocks: &[BlockRecord],
    evm_blocks: &[BlockRecord],
    limits: Limits,
    node: &str,
) -> Arc<Server<Fjall>> {
    let store = Store::open_fjall(dir.join("index"), 1 << 20).unwrap();
    store.append(blocks).unwrap();
    let evm = EvmIndex::open(dir.join("evm"), "test-1", 1).unwrap();
    evm.append(evm_blocks).unwrap();
    let progress = Arc::new(Progress::default());
    progress.saw(blocks.last().map_or(0, |b| b.height));
    let api = Api {
        store: Arc::new(store),
        evm: Arc::new(evm),
        node: Node::new(vec![node.into()], Duration::from_secs(5)),
        progress,
        first_height: 1,
        max_lag: 1,
    };
    Server::new(api, limits)
}

/// Sends one request on its own connection. Returns status, headers and body.
async fn send(
    port: u16,
    method: &str,
    target: &str,
    body: &str,
) -> (u16, String, String) {
    let mut stream = TcpStream::connect(("127.0.0.1", port)).await.unwrap();
    let length = body.len();
    let request = format!(
        "{method} {target} HTTP/1.1\r\nhost: x\r\nconnection: close\r\n\
         content-length: {length}\r\n\r\n{body}"
    );
    stream.write_all(request.as_bytes()).await.unwrap();
    let mut reply = String::new();
    stream.read_to_string(&mut reply).await.unwrap();
    let (head, body) = reply.split_once("\r\n\r\n").unwrap();
    (
        head[9..12].parse().unwrap(),
        head.to_lowercase(),
        body.to_string(),
    )
}

async fn get(port: u16, target: &str) -> (u16, Value) {
    let (status, _, body) = send(port, "GET", target, "").await;
    (status, serde_json::from_str(&body).unwrap())
}

async fn post(port: u16, body: &str) -> (u16, Value) {
    let (status, _, body) = send(port, "POST", "/", body).await;
    (status, serde_json::from_str(&body).unwrap_or_default())
}

fn encoded(text: &str) -> String {
    form_urlencoded::byte_serialize(text.as_bytes()).collect()
}

#[tokio::test(flavor = "multi_thread")]
async fn a_transaction_is_encoded_like_go() {
    let dir = tempfile::tempdir().unwrap();
    let port = start(dir.path(), &blocks(), FAST, "http://127.0.0.1:1").await;
    let hash = json::hash(&tx(0, "again", vec![]).hash);
    let (status, head, body) =
        send(port, "GET", &format!("/tx?hash=0x{hash}"), "").await;
    let expected = format!(
        r#"{{"jsonrpc":"2.0","id":-1,"result":{{"hash":"{hash}","height":"3","index":0,"tx_result":{{"code":0,"data":null,"log":"\u003ca \u0026 b\u003e\u2028","info":"","gas_wanted":"-1","gas_used":"9223372036854775807","events":[{{"type":"bank.v1.Send","attributes":[{{"key":"amount","value":"5","index":true}},{{"key":"note","value":"hidden","index":false}}]}}],"codespace":""}},"tx":"YWdhaW4="}}}}"#
    );
    assert_eq!((status, body), (200, expected));
    assert!(head.contains("cache-control: public, max-age=86400"));

    // Go would let clients keep this error for a day.
    let missing =
        r#"{"jsonrpc":"2.0","id":"a","method":"tx","params":{"hash":"AAEC"}}"#;
    let (status, head, body) = send(port, "POST", "/", missing).await;
    let expected = r#"{"jsonrpc":"2.0","id":"a","error":{"code":-32603,"message":"Internal error","data":"tx (000102) not found"}}"#;
    assert_eq!((status, body.as_str()), (200, expected));
    assert!(!head.contains("cache-control"));
}

#[tokio::test(flavor = "multi_thread")]
async fn a_missing_block_is_an_error_and_not_an_empty_result() {
    let dir = tempfile::tempdir().unwrap();
    let mut partial = blocks();
    partial.remove(0);
    let port = start(dir.path(), &partial, FAST, "http://127.0.0.1:1").await;
    for target in [
        "/tx?hash=0x00".to_string(),
        format!(
            "/tx_search?query={}",
            encoded(r#""bank.v1.Send.amount = '9'""#)
        ),
        format!("/block_search?query={}", encoded(r#""tick.n = '9'""#)),
    ] {
        let (status, body) = get(port, &target).await;
        assert_eq!(status, 500, "{target}");
        assert_eq!(
            body["error"]["data"],
            "heights 1..=1 are not indexed, the last indexed height is 4",
            "{target}"
        );
    }
    let (_, body) = get(port, "/coverage").await;
    assert_eq!(body["result"]["missing_heights"], "1");
    assert_eq!(body["result"]["coverage"][0]["min_height"], "2");
}

#[tokio::test(flavor = "multi_thread")]
async fn events_come_in_execution_order_from_every_inclusion() {
    let dir = tempfile::tempdir().unwrap();
    let port = start(dir.path(), &blocks(), FAST, "http://127.0.0.1:1").await;
    let search = |params: String| async move {
        let body =
            format!(r#"{{"id":1,"method":"event_search","params":{params}}}"#);
        post(port, &body).await.1["result"].clone()
    };

    // `note` is not marked for indexing, and height 1 is a repeated transaction.
    let hidden = r#"{"filter":{"attributes":[{"key":"note","eq":"hidden"}]}}"#;
    let found = search(hidden.into()).await;
    let heights: Vec<_> = found["events"]
        .as_array()
        .unwrap()
        .iter()
        .map(|e| e["height"].clone())
        .collect();
    assert_eq!(heights, ["1", "3"]);

    // Begin block, then the two events without a begin mark, with `mode` gone.
    let ticks = r#"{"filter":{"type":"tick","max_height":"1"}}"#;
    let found = search(ticks.into()).await;
    let seen: Vec<_> = found["events"]
        .as_array()
        .unwrap()
        .iter()
        .map(|e| {
            (
                e["phase"].as_str().unwrap(),
                &e["event_index"],
                &e["event"]["tick"],
            )
        })
        .map(|(phase, index, attributes)| {
            format!("{phase} {index} {attributes}")
        })
        .collect();
    let expected = [
        r#"begin_block 0 {"n":"1"}"#,
        r#"end_block 0 {"n":"2"}"#,
        r#"end_block 1 {"n":"3"}"#,
    ];
    assert_eq!(seen, expected);
    let none = r#"{"filter":{"attributes":[{"key":"mode","exists":true}]}}"#;
    assert_eq!(search(none.into()).await["events"], Value::Array(vec![]));

    // Pages of one give the same list as one large page, with and without an
    // index to read.
    for filter in [
        r#"{}"#,
        r#"{"type":"tick"}"#,
        r#"{"phases":["tx","end_block"]}"#,
    ] {
        let whole = search(format!(r#"{{"filter":{filter}}}"#)).await;
        let mut pages = vec![];
        let mut cursor = String::new();
        loop {
            let params = format!(
                r#"{{"filter":{filter},"limit":"1","cursor":"{cursor}"}}"#
            );
            let page = search(params).await;
            pages.extend(page["events"].as_array().unwrap().clone());
            match page["next_cursor"].as_str() {
                Some(next) => cursor = next.into(),
                None => break,
            }
        }
        assert!(pages.len() > 2, "{filter}");
        assert_eq!(Value::Array(pages), whole["events"], "{filter}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn json_rpc_follows_the_rules_of_the_node() {
    let dir = tempfile::tempdir().unwrap();
    let port = start(dir.path(), &blocks(), FAST, "http://127.0.0.1:1").await;
    let health = r#"{"jsonrpc":"2.0","id":1,"method":"health"}"#;
    assert_eq!(post(port, health).await.1["result"], serde_json::json!({}));

    // Notifications get no reply, and one reply is not wrapped in a list.
    let batch = format!(r#"[{{"method":"health"}},{health}]"#);
    assert_eq!(post(port, &batch).await.1["id"], 1);
    assert_eq!(send(port, "POST", "/", "[]").await.2, "");
    let two = format!("[{health},{health}]");
    assert_eq!(post(port, &two).await.1.as_array().unwrap().len(), 2);

    let many = format!("[{}]", vec![health; 11].join(","));
    let (status, body) = post(port, &many).await;
    assert_eq!(
        (status, &body["error"]["code"]),
        (200, &Value::from(-32600))
    );

    for (body, status, code) in [
        ("{", 500, -32700),
        (r#"{"id":true,"method":"health"}"#, 500, -32700),
        (r#"{"id":1,"method":"status"}"#, 200, -32601),
        (
            r#"{"id":1,"method":"tx_search","params":["tx.height=1"]}"#,
            200,
            -32602,
        ),
        (
            r#"{"id":1,"method":"tx_search","params":{"page":1}}"#,
            200,
            -32602,
        ),
        (r#"{"id":1,"method":"tx_search"}"#, 200, -32603),
    ] {
        let (got, reply) = post(port, body).await;
        assert_eq!(
            (got, &reply["error"]["code"]),
            (status, &Value::from(code)),
            "{body}"
        );
    }
    let (status, reply) = post(port, &"x".repeat(MAX_BODY + 1)).await;
    assert_eq!(
        (status, &reply["error"]["code"]),
        (400, &Value::from(-32600))
    );
    assert_eq!(send(port, "GET", "/status", "").await.0, 404);
}

#[tokio::test(flavor = "multi_thread")]
async fn quotes_in_a_url_need_no_escapes() {
    let dir = tempfile::tempdir().unwrap();
    let port = start(dir.path(), &blocks(), FAST, "http://127.0.0.1:1").await;
    // Two requests on one connection, as `curl` sends them. The body holds the
    // same characters and must arrive unchanged.
    let body = r#"{"id":"<\"é>","method":"health"}"#;
    let request = format!(
        "GET /tx_search?query=\"tx.height>2\" HTTP/1.1\r\nhost: x\r\n\r\n\
         POST / HTTP/1.1\r\nhost: x\r\ncontent-length: {}\r\n\r\n{body}\
         GET /tx_search?query=\"tx.height<3\" HTTP/1.1\r\nhost: x\r\nconnection: close\r\n\r\n",
        body.len()
    );
    let mut stream = TcpStream::connect(("127.0.0.1", port)).await.unwrap();
    let mut replies = String::new();
    for part in request.split_inclusive(&format!("\r\n\r\n{body}")) {
        for byte in part.split_inclusive("\r\n\r\n") {
            stream.write_all(byte.as_bytes()).await.unwrap();
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
    }
    stream.read_to_string(&mut replies).await.unwrap();
    assert_eq!(replies.matches("HTTP/1.1 200").count(), 3, "{replies}");
    // "again" is at heights 1 and 3, and only its last inclusion counts.
    assert_eq!(
        replies.matches(r#""total_count":"2""#).count(),
        1,
        "{replies}"
    );
    assert_eq!(
        replies.matches(r#""total_count":"1""#).count(),
        1,
        "{replies}"
    );
    assert!(replies.contains(r#""id":"\u003c\"é\u003e""#), "{replies}");
}

#[tokio::test(flavor = "multi_thread")]
async fn metrics_show_heights_and_count_calls() {
    let dir = tempfile::tempdir().unwrap();
    let mut gap = blocks();
    gap.remove(1);
    let server = server(dir.path(), &gap, &blocks(), FAST, "http://127.0.0.1:1");
    let port = listen(server.clone()).await;
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let metrics = listener.local_addr().unwrap().port();
    tokio::spawn(server.serve_metrics(listener));

    let search = |query: &str| {
        format!("/tx_search?query={}", encoded(&format!("{query:?}")))
    };
    assert_eq!(get(port, &search("tx.height = 1")).await.0, 200);
    assert_eq!(get(port, &search("tx.height = 2")).await.0, 500);
    let logs = r#"{"id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x9","toBlock":"0x9"}]}"#;
    assert!(post(port, logs).await.1["error"].is_object());
    // Parameters that do not fit are a request too.
    post(port, r#"{"id":1,"method":"block_search","params":["one"]}"#).await;
    // A name from a client does not become a series.
    post(port, r#"{"id":1,"method":"made_up"}"#).await;

    // A connection that sends nothing holds up the next one only for a moment.
    let _idle = TcpStream::connect(("127.0.0.1", metrics)).await.unwrap();
    let start = Instant::now();
    let (status, head, text) = send(metrics, "GET", "/metrics", "").await;
    assert!(
        start.elapsed() < Duration::from_secs(8),
        "{:?}",
        start.elapsed()
    );
    assert_eq!(status, 200);
    assert!(
        head.contains("content-type: text/plain; version=0.0.4"),
        "{head}"
    );
    for line in [
        "# HELP nibiru_search_indexed_height Highest indexed height.",
        "# TYPE nibiru_search_indexed_height gauge",
        "nibiru_search_indexed_height 4",
        "nibiru_search_missing_heights 1",
        "nibiru_search_evm_indexed_height 4",
        "nibiru_search_evm_missing_heights 0",
        "nibiru_search_node_height 4",
        "# TYPE nibiru_search_requests_total counter",
        "nibiru_search_requests_total{method=\"tx_search\"} 2",
        "nibiru_search_requests_total{method=\"block_search\"} 1",
        "nibiru_search_requests_total{method=\"event_search\"} 0",
        "nibiru_search_not_indexed_total{method=\"tx_search\"} 1",
        "nibiru_search_not_indexed_total{method=\"eth_getLogs\"} 1",
        "nibiru_search_time_limit_total{method=\"tx_search\"} 0",
        "nibiru_search_busy_total{method=\"tx_search\"} 0",
        "nibiru_search_replies_full_total{method=\"tx_search\"} 0",
    ] {
        assert!(text.lines().any(|l| l == line), "{line} is not in\n{text}");
    }
    let series = text.lines().filter(|l| l.contains("{method=")).count();
    assert_eq!(series, 5 * (METHODS.len() + eth::names().count()));
    // The public port does not have them, and this port has nothing else.
    assert_eq!(send(port, "GET", "/metrics", "").await.0, 404);
    assert_eq!(send(metrics, "GET", "/health", "").await.0, 404);
}

/// Every value holds the word "secret", also where an answer would hide it.
#[tokio::test(flavor = "multi_thread")]
async fn the_log_of_slow_searches_has_no_values() {
    let dir = tempfile::tempdir().unwrap();
    let limits = Limits {
        search_time: Duration::ZERO,
        ..FAST
    };
    let server = server(
        dir.path(),
        &blocks(),
        &blocks(),
        limits,
        "http://127.0.0.1:1",
    );
    let port = listen(server.clone()).await;
    let call = |method: &str, params: Value| {
        serde_json::json!({"id": 1, "method": method, "params": params})
            .to_string()
    };
    let known = json::hash(&tx(0, "again", vec![]).hash);
    let calls = [
        (
            call("tx_search", serde_json::json!({"query":
                "a.b='secret' AND c.d CONTAINS 'secret' AND e.f EXISTS AND g.h>=77123 AND tx.height>0"})),
            "tx_search: a.b = AND c.d CONTAINS AND e.f EXISTS AND g.h >= AND tx.height >",
        ),
        (
            call("tx_search", serde_json::json!({"filter": {"max_height": "4", "events": [
                {"type": "tick", "attributes": [
                    {"key": "n", "eq": "secret"}, {"key": "x\ny", "json_string_eq": "secret"}]}]}})),
            "tx_search: tx.height <= AND tick.n = AND tick.x\\ny = JSON",
        ),
        (
            call("block_search", serde_json::json!({"query": "tick.n='secret'"})),
            "block_search: tick.n =",
        ),
        (
            call("event_search", serde_json::json!({"filter": {
                "phases": ["tx"], "attributes": [{"key": "n", "eq": "secret"}]}})),
            "event_search: phase = AND *.n =",
        ),
        (
            call("eth_getLogs", serde_json::json!([{
                "fromBlock": "0x1", "toBlock": "0x4", "secret": "secret",
                "address": format!("0x{}", "77".repeat(20)),
                "topics": [null, format!("0x{}", "77".repeat(32))]}])),
            "eth_getLogs: fromBlock AND toBlock AND address AND topics[1]",
        ),
    ];
    for (body, expected) in &calls {
        server.slow.limit.reset();
        let reply = post(port, body).await.1.to_string();
        assert!(
            reply.contains("context deadline exceeded"),
            "{body}: {reply}"
        );
        let lines = server.slow.lines.lock().unwrap().clone();
        assert_eq!(
            lines.last(),
            Some(&format!("time limit reached: {expected}"))
        );
    }
    server.slow.limit.reset();
    get(port, &format!("/tx?hash=0x{known}&prove=true")).await;
    // The last call was less than a second ago, so this one is not logged.
    post(port, &calls[0].0).await;
    let lines = server.slow.lines.lock().unwrap().clone();
    assert_eq!(lines.len(), calls.len() + 1);
    assert_eq!(lines.last().unwrap(), "time limit reached: tx: tx.hash =");
    for value in ["secret", "77", known.as_str()] {
        assert!(
            lines.iter().all(|line| !line.contains(value)),
            "{value} in {lines:?}"
        );
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn slow_and_surplus_searches_end_with_an_error() {
    let dir = tempfile::tempdir().unwrap();
    let limits = Limits {
        searches: 1,
        search_time: Duration::ZERO,
        ..FAST
    };
    let port = start(dir.path(), &blocks(), limits, "http://127.0.0.1:1").await;
    let query = format!("/event_search?filter={}", encoded("{}"));
    let (status, body) = get(port, &query).await;
    assert_eq!(
        (status, &body["error"]["data"]),
        (500, &"context deadline exceeded".into())
    );

    // Something else holds the only place for as long as the test runs.
    let dir = tempfile::tempdir().unwrap();
    let limits = Limits {
        searches: 1,
        search_time: Duration::from_millis(300),
        ..FAST
    };
    let server = server(
        dir.path(),
        &blocks(),
        &blocks(),
        limits,
        "http://127.0.0.1:1",
    );
    let _place = server.searches.clone().try_acquire_owned().unwrap();
    let progress = server.api.progress.clone();
    let port = listen(server).await;
    let (status, body) = get(port, &query).await;
    let busy = "too many searches are running, try again";
    assert_eq!((status, &body["error"]["data"]), (500, &busy.into()));
    let eth = |method, param| {
        format!(r#"{{"id":1,"method":"{method}","params":[{param}]}}"#)
    };
    for (method, param) in
        [("eth_getLogs", "{}"), ("eth_getBlockReceipts", r#""0x1""#)]
    {
        let (_, body) = post(port, &eth(method, param)).await;
        assert_eq!(body["error"]["message"], busy, "{method}");
    }
    // Health and receipts still answer while searches are blocked.
    let hash = format!(r#""0x{}""#, "00".repeat(32));
    let (_, body) = post(port, &eth("eth_getTransactionReceipt", &hash)).await;
    assert_eq!(body.get("result"), Some(&Value::Null));
    // Health fails 30 seconds after the last report, and this test can be slow.
    progress.saw(4);
    assert_eq!(get(port, "/health").await.0, 200);
}

/// Answers every `/block` with these transactions and counts the requests.
fn fake_node(txs: &[&str]) -> (String, Arc<AtomicUsize>) {
    use base64::Engine as _;
    use std::io::{Read, Write};
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    let txs: Vec<_> = txs
        .iter()
        .map(|tx| base64::prelude::BASE64_STANDARD.encode(tx))
        .collect();
    let result = serde_json::json!({"block_id": {"hash": "AB"}, "block": {"data": {"txs": txs}}});
    let body = format!(r#"{{"jsonrpc":"2.0","id":-1,"result":{result}}}"#);
    let calls = Arc::new(AtomicUsize::new(0));
    let counter = calls.clone();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let mut stream = stream.unwrap();
            let _ = stream.read(&mut [0; 4096]);
            counter.fetch_add(1, Ordering::Relaxed);
            let length = body.len();
            let _ = write!(
                stream,
                "HTTP/1.1 200 OK\r\nconnection: close\r\ncontent-length: {length}\r\n\r\n{body}"
            );
        }
    });
    (url, calls)
}

#[tokio::test(flavor = "multi_thread")]
async fn blocks_and_proofs_come_from_the_node_for_one_page() {
    let (url, calls) = fake_node(&["again", "t3"]);
    let dir = tempfile::tempdir().unwrap();
    let port = start(dir.path(), &blocks(), FAST, &url).await;
    let query = encoded(r#""tick.n = '1'""#);
    let (_, body) = get(
        port,
        &format!("/block_search?query={query}&per_page=1&page=2"),
    )
    .await;
    assert_eq!(body["result"]["total_count"], "4");
    assert_eq!(body["result"]["blocks"][0]["block_id"]["hash"], "AB");
    assert_eq!(calls.load(Ordering::Relaxed), 1);

    let hash = json::hash(&tx(0, "again", vec![]).hash);
    let (_, body) = get(port, &format!("/tx?hash=0x{hash}&prove=true")).await;
    let expected = TxProof::new(&[b"again".to_vec(), b"t3".to_vec()], 0);
    assert_eq!(
        body["result"]["proof"],
        serde_json::to_value(expected).unwrap()
    );
    // Height 1 holds another transaction at this index.
    let hash = json::hash(&tx(0, "t1", vec![]).hash);
    let (status, _) = get(port, &format!("/tx?hash=0x{hash}&prove=true")).await;
    assert_eq!(status, 500);
}

#[tokio::test(flavor = "multi_thread")]
async fn ethereum_calls_share_the_server_and_its_limits() {
    let mut blocks = blocks();
    let log = |address: &str| serde_json::json!({"address": address, "topics": [], "data": "AQ==", "block_number": "4"});
    let address = format!("0x{}", "11".repeat(20));
    let logs = serde_json::json!([log(&address), log("0x22")]).to_string();
    let logs = event("eth.evm.v1.EventTxLog", &[("logs", &logs, true)]);
    blocks[3].txs = vec![tx(0, "evm", vec![logs])];

    let dir = tempfile::tempdir().unwrap();
    let port = start(dir.path(), &blocks, FAST, "http://127.0.0.1:1").await;
    let call = |method: &str, params: &str| {
        format!(
            r#"{{"jsonrpc":"2.0","id":"x","method":"{method}","params":{params}}}"#
        )
    };
    let all = call("eth_getLogs", r#"[{"fromBlock":"0x1"}]"#);
    let (status, reply) = post(port, &all).await;
    assert_eq!((status, &reply["id"]), (200, &"x".into()));
    assert_eq!(reply["result"].as_array().unwrap().len(), 2);
    assert_eq!(reply["result"][0]["address"], *address);
    assert_eq!(reply["result"][0]["data"], "0x01");

    // Both kinds of search in one batch.
    let search =
        r#"{"id":1,"method":"tx_search","params":{"query":"tx.height > 0"}}"#;
    let unknown = call(
        "eth_getTransactionReceipt",
        &format!(r#"["0x{}"]"#, "00".repeat(32)),
    );
    let (_, both) = post(port, &format!("[{search},{unknown}]")).await;
    assert_eq!(both[0]["result"]["total_count"], "4");
    assert_eq!(both[1].get("result"), Some(&Value::Null));

    // A refused search leaves nothing of its reply beside the one that works.
    let refused = call("eth_getLogs", r#"[{"toBlock":"0x9"}]"#);
    let (_, _, good) = send(port, "POST", "/", &all).await;
    let (_, _, bad) = send(port, "POST", "/", &refused).await;
    assert!(
        bad.contains(r#""error":"#) && !bad.contains(r#""result":"#),
        "{bad}"
    );
    let (_, _, batch) =
        send(port, "POST", "/", &format!("[{all},{refused},{all}]")).await;
    assert_eq!(batch, format!("[{good},{bad},{good}]"));

    for (method, params, code) in [
        ("eth_getLogs", "[]", -32602),
        ("eth_getLogs", r#"[{"toBlock":"0x9"}]"#, -32000),
        ("eth_chainId", "[]", -32601),
    ] {
        let (_, reply) = post(port, &call(method, params)).await;
        assert_eq!(reply["error"]["code"], code, "{method} {params}");
    }
    let (_, body) = get(port, "/coverage").await;
    assert_eq!(body["result"]["evm_coverage"], body["result"]["coverage"]);

    let dir = tempfile::tempdir().unwrap();
    let limits = Limits {
        search_time: Duration::ZERO,
        ..FAST
    };
    let port = start(dir.path(), &blocks, limits, "http://127.0.0.1:1").await;
    let (_, reply) = post(port, &all).await;
    let late = serde_json::json!({"code": -32000, "message": "context deadline exceeded"});
    assert_eq!(reply["error"], late);
}

#[tokio::test(flavor = "multi_thread")]
async fn health_fails_while_the_ethereum_index_is_behind() {
    let (dir, blocks) = (tempfile::tempdir().unwrap(), blocks());
    // One block behind is allowed here, two are not.
    for (evm_blocks, status) in [(3, 200), (2, 500)] {
        let dir = dir.path().join(evm_blocks.to_string());
        std::fs::create_dir(&dir).unwrap();
        let server = server(
            &dir,
            &blocks,
            &blocks[..evm_blocks],
            FAST,
            "http://127.0.0.1:1",
        );
        let port = listen(server).await;
        assert_eq!(get(port, "/health").await.0, status);
    }
}

#[path = "limits_test.rs"]
mod limits;

#[tokio::test(flavor = "multi_thread")]
async fn coverage_names_the_chain_and_its_newest_indexed_block() {
    let dir = tempfile::tempdir().unwrap();
    let mut split = blocks();
    split.remove(1);
    let port = listen(server(
        dir.path(),
        &split,
        &blocks(),
        FAST,
        "http://127.0.0.1:1",
    ))
    .await;
    let (_, body) = get(port, "/coverage").await;
    let result = &body["result"];
    assert_eq!(result["coverage"][1]["max_height"], "4");
    assert_eq!(result["chain_id"], "test-1");
    assert_eq!(result["highest_height"], "4");
    assert_eq!(result["highest_hash"], "04".repeat(32));
    for name in [
        "first_height",
        "latest_height",
        "missing_heights",
        "evm_coverage",
        "keys_read",
    ] {
        assert!(!result[name].is_null(), "{name}");
    }

    let dir = tempfile::tempdir().unwrap();
    let port = start(dir.path(), &[], FAST, "http://127.0.0.1:1").await;
    let (status, body) = get(port, "/coverage").await;
    assert_eq!(
        (status, &body["result"]["coverage"]),
        (200, &Value::Array(vec![]))
    );
    for name in ["chain_id", "highest_height", "highest_hash"] {
        assert!(body["result"].get(name).is_none(), "{name}");
    }
}
