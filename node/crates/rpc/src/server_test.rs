//! Sends the same requests to a live Go node and to this server in front of
//! it. They need `go`.

use std::io::{Read, Write};
use std::net::TcpStream;

use super::*;
use crate::go_node::tests::GoProcess;
use crate::GoNode;

/// Starts a server on its own threads, for the rest of the test process.
pub(crate) fn start(url: &str, config: Config) -> String {
    let node = Arc::new(GoNode::connect(url).unwrap());
    serve(Server::new(node.clone(), Some(node), config))
}

pub(crate) fn serve(server: Arc<Server>) -> String {
    let (sender, receiver) = std::sync::mpsc::channel();
    std::thread::spawn(move || {
        tokio::runtime::Runtime::new().unwrap().block_on(async {
            let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
            sender.send(listener.local_addr().unwrap()).unwrap();
            server.serve(listener).await;
        })
    });
    receiver.recv().unwrap().to_string()
}

#[derive(Debug, PartialEq, Eq)]
struct Answer {
    status: String,
    /// The headers that clients and caches read, sorted.
    headers: Vec<String>,
    body: String,
}

/// Sends the request bytes as they are.
fn exchange(address: &str, request: &str) -> Answer {
    let mut stream = TcpStream::connect(address).unwrap();
    stream.write_all(request.as_bytes()).unwrap();
    let mut answer = Vec::new();
    // The server may close while the rest of a refused body is in flight.
    let _ = stream.read_to_end(&mut answer);
    let answer = String::from_utf8(answer).unwrap();
    let (head, body) = answer.split_once("\r\n\r\n").unwrap_or_default();
    let mut lines = head.lines();
    let status = lines.next().unwrap_or_default().to_string();
    let mut headers: Vec<_> = lines
        .map(str::to_lowercase)
        .filter_map(|line| match line.split_once(':')? {
            ("content-type" | "cache-control", _) => Some(line),
            _ => None,
        })
        .collect();
    headers.sort();
    let chunked = head.to_lowercase().contains("transfer-encoding: chunked");
    let body = if chunked { unchunk(body) } else { body.into() };
    Answer {
        status,
        headers,
        body,
    }
}

fn unchunk(mut body: &str) -> String {
    let mut whole = String::new();
    while let Some((size, rest)) = body.split_once("\r\n") {
        let size = usize::from_str_radix(size, 16).unwrap();
        whole += &rest[..size];
        body = rest[size..].trim_start_matches("\r\n");
    }
    whole
}

pub(crate) fn get(target: &str) -> String {
    format!("GET {target} HTTP/1.1\r\nHost: node\r\nConnection: close\r\n\r\n")
}

fn post(target: &str, kind: &str, body: &str) -> String {
    format!(
        "POST {target} HTTP/1.1\r\nHost: node\r\nConnection: close\r\n\
         Content-Type: {kind}\r\nContent-Length: {}\r\n\r\n{body}",
        body.len()
    )
}

pub(crate) fn json_body(body: &str) -> String {
    post("/", "application/json", body)
}

pub(crate) fn rpc(method: &str, params: &str) -> String {
    json_body(&format!(
        r#"{{"jsonrpc":"2.0","id":"x<","method":"{method}","params":{params}}}"#
    ))
}

/// Without arguments, and with every height if the method reads one.
pub(crate) fn plain_requests(method: &Method, latest: i64) -> Vec<String> {
    let mut requests = Vec::new();
    requests.push(get(&format!("/{}", method.name)));
    if !matches!(method.name, "broadcast_tx_commit") {
        requests.push(rpc(method.name, "{}"));
        requests.push(rpc(method.name, "[]"));
    }
    if method.args.first() == Some(&"height") {
        for height in -1..=latest + 2 {
            requests.push(get(&format!("/{}?height={height}", method.name)));
            let params = format!(r#"{{"height":"{height}"}}"#);
            requests.push(rpc(method.name, &params));
        }
        for bad in [
            "x",
            "\"x\"",
            "1.5",
            "\"1.5\"",
            "0x5",
            "\"\"",
            "null",
            "true",
            "\"99999999999999999999\"",
            "[1]",
            "\"null\"",
        ] {
            requests.push(get(&format!("/{}?height={bad}", method.name)));
        }
        for bad in ["5", "\"x\"", "\"1.5\"", "null", "true", "\"01\""] {
            let params = format!(r#"{{"height":{bad}}}"#);
            requests.push(rpc(method.name, &params));
        }
    }
    requests
}

/// Sends every request to both nodes and shows where the answers differ.
pub(crate) fn compare(go: &str, rust: &str, requests: &[String]) {
    let mut different = Vec::new();
    for request in requests {
        let go = exchange(go, request);
        let rust = exchange(rust, request);
        if go != rust {
            let request = &request[..request.len().min(300)];
            different.push(format!("{request}\nGo:   {go:?}\nRust: {rust:?}"));
        }
    }
    let count = different.len();
    for difference in &different {
        println!("== {}", difference.replace('\n', " | "));
    }
    assert_eq!(count, 0, "of {} requests", requests.len());
}

#[test]
fn answers_as_the_go_node() {
    let go = GoProcess::start();
    let go_address = go.url.strip_prefix("http://").unwrap().to_string();
    let rust_address = start(&go.url, Config::default());
    let node = GoNode::connect(&go.url).unwrap();
    let latest = node.heights().unwrap().latest;
    let (id, block) = node.block(3).unwrap().unwrap();
    let hash = hex::encode_upper(&id.hash);
    let base64 = |bytes: &[u8]| {
        use base64::{prelude::BASE64_STANDARD, Engine};
        BASE64_STANDARD.encode(bytes)
    };
    let hash64 = base64(&id.hash);
    let tx = base64(&block.txs.first().cloned().unwrap_or_default());
    let known_tx = base64(&tx_hash(b"last=1"));

    let mut requests = Vec::new();
    // Every method without arguments, and every one that reads a height.
    for method in METHODS {
        requests.extend(plain_requests(method, latest));
    }
    // Hashes, pages, chunks and queries.
    for target in [
        format!("/block_by_hash?hash=0x{hash}"),
        format!("/header_by_hash?hash=0x{hash}"),
        format!("/header_by_hash?hash={hash}"),
        format!("/header_by_hash?hash=\"{hash}\""),
        "/header_by_hash?hash=0x12".into(),
        "/header_by_hash?hash=0x123".into(),
        "/header_by_hash?hash=0x1g".into(),
        "/blockchain?minHeight=2&maxHeight=4".into(),
        "/blockchain?minHeight=4&maxHeight=2".into(),
        "/blockchain?minHeight=-1".into(),
        "/blockchain?maxHeight=1000".into(),
        "/validators?page=1&per_page=1".into(),
        "/validators?page=2&per_page=1".into(),
        "/validators?page=3&per_page=1".into(),
        "/validators?page=0".into(),
        "/validators?per_page=-5".into(),
        "/validators?per_page=1000".into(),
        "/genesis_chunked?chunk=0".into(),
        "/genesis_chunked?chunk=1".into(),
        "/genesis_chunked?chunk=-1".into(),
        "/unconfirmed_txs?limit=3".into(),
        "/abci_query?path=\"/echo\"&data=\"a<b\"&height=3&prove=true".into(),
        "/abci_query?path=\"/echo\"&data=0x00ff".into(),
        "/abci_query?path=\"/echo\"&prove=1".into(),
        "/abci_query?path=0x2f6563686f".into(),
        "/abci_query?path=bare".into(),
        "/abci_query?path=\"/store\"&data=\"name\"".into(),
        "/check_tx?tx=\"a=b\"".into(),
        "/check_tx?tx=\"bad\"".into(),
        "/check_tx?tx=5".into(),
        "/broadcast_tx_sync?tx=\"bad\"".into(),
        // Both have it in the cache of the same mempool.
        "/broadcast_tx_sync?tx=\"last=1\"".into(),
        "/broadcast_tx_async?tx=\"last=1\"".into(),
        "/broadcast_tx_commit?tx=\"last=1\"".into(),
        "/broadcast_tx_commit?tx=\"bad\"".into(),
        "/tx_search?query=\"tx.height>3\"&per_page=1&prove=true".into(),
        "/tx_search?query=\"tx.height>".into(),
        "/block_search?query=\"block.height>3\"".into(),
        format!("/tx?hash=0x{}", hex::encode(tx_hash(b"last=1"))),
        "/tx?hash=0x12".into(),
        "/tx?hash=5".into(),
        "/nothing".into(),
        "/block/".into(),
        "/health?unknown=1".into(),
    ] {
        requests.push(get(&target));
    }
    for (method, params) in [
        ("block_by_hash", format!(r#"{{"hash":"{hash64}"}}"#)),
        ("block_by_hash", format!(r#"["{hash64}"]"#)),
        ("block_by_hash", r#"["***"]"#.into()),
        ("block_by_hash", "[5]".into()),
        ("header_by_hash", format!(r#"["{hash}"]"#)),
        ("header_by_hash", r#"["xyz"]"#.into()),
        ("header_by_hash", "[5]".into()),
        ("block", r#"["2"]"#.into()),
        ("block", r#"["2","3"]"#.into()),
        ("block", "5".into()),
        ("block", "\"x\"".into()),
        ("health", "[1]".into()),
        ("health", "null".into()),
        ("abci_query", r#"["/echo","00ff","7",true]"#.into()),
        ("abci_query", r#"{"path":"/echo","data":"0"}"#.into()),
        ("abci_query", r#"{"path":5}"#.into()),
        ("abci_query", r#"{"prove":"x"}"#.into()),
        ("check_tx", format!(r#"{{"tx":"{tx}"}}"#)),
        ("broadcast_evidence", r#"{"evidence":null}"#.into()),
        ("tx", format!(r#"["{known_tx}",true]"#)),
        (
            "tx_search",
            r#"["tx.height>3",false,"1","2","desc"]"#.into(),
        ),
        ("check_tx", r#"{"tx":"***"}"#.into()),
        ("check_tx", r#"{"tx":5}"#.into()),
        ("nothing", "{}".into()),
    ] {
        requests.push(rpc(method, &params));
    }
    // Bodies.
    let health = r#"{"jsonrpc":"2.0","id":1,"method":"health"}"#;
    let genesis = r#"{"jsonrpc":"2.0","id":2,"method":"genesis"}"#;
    let long = format!("[{}]", [health; 11].join(","));
    for body in [
        "{",
        "[]",
        "{}",
        "null",
        &format!("[{health},{genesis}]"),
        &format!("[{genesis},{genesis}]"),
        &format!("[{genesis}]"),
        &format!("[{health},{{\"method\":\"health\"}}]"),
        r#"{"jsonrpc":"2.0","method":"health"}"#,
        r#"{"jsonrpc":"2.0","id":null,"method":"health"}"#,
        r#"{"jsonrpc":"2.0","id":1.7,"method":"health"}"#,
        r#"{"jsonrpc":"2.0","id":true,"method":"health"}"#,
        r#"{"jsonrpc":"2.0","id":"","method":"health"}"#,
        r#"{"jsonrpc":"2.0","id":-1,"method":"block","params":{"height":"1"}}"#,
        &long,
    ] {
        requests.push(json_body(body));
    }
    requests.push(post(
        "/block?height=2",
        "application/x-www-form-urlencoded",
        "height=3",
    ));
    requests.push(post(
        "/block",
        "application/x-www-form-urlencoded",
        "height=3",
    ));
    requests.push(json_body(&" ".repeat(1_000_001)));

    compare(&go_address, &rust_address, &requests);

    // A transaction that waits for its block.
    let sent =
        exchange(&rust_address, &get("/broadcast_tx_commit?tx=\"new=1\""));
    let sent: Value = serde_json::from_str(&sent.body).unwrap();
    let hash = base64(&tx_hash(b"new=1"));
    let found: Value = loop {
        match node.call("tx", serde_json::json!({ "hash": hash })) {
            Ok(found) => break serde_json::from_str(found.get()).unwrap(),
            Err(_) => std::thread::sleep(Duration::from_millis(50)),
        }
    };
    assert_eq!(sent["result"]["check_tx"]["code"], 0, "{sent}");
    for field in ["height", "hash", "tx_result"] {
        assert_eq!(sent["result"][field], found[field], "{field}");
    }
}
