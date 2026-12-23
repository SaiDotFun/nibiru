//! Limits, disconnects and failures of the node.

use std::net::TcpListener as StdListener;

use super::*;

/// A server for `blocks`. `latest` is what the ingesting side has reported.
async fn serve(
    blocks: &[BlockRecord],
    limits: Limits,
    urls: &[String],
    latest: Option<u64>,
) -> (tempfile::TempDir, u16) {
    let dir = tempfile::tempdir().unwrap();
    let store = Store::open_fjall(dir.path().join("index"), 1 << 20).unwrap();
    store.append(blocks).unwrap();
    let evm = EvmIndex::open(dir.path().join("evm"), "test-1", 1).unwrap();
    evm.append(blocks).unwrap();
    let progress = Arc::new(Progress::default());
    if let Some(latest) = latest {
        progress.saw(latest);
    }
    let api = Api {
        store: Arc::new(store),
        evm: Arc::new(evm),
        // The binary gives the node the same time.
        node: Node::new(urls.to_vec(), limits.search_time),
        progress,
        first_height: 1,
        max_lag: 1,
    };
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let port = listener.local_addr().unwrap().port();
    tokio::spawn(Server::new(api, limits).serve(listener));
    (dir, port)
}

/// Accepts connections and never answers.
fn silent() -> (StdListener, String) {
    let listener = StdListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    (listener, url)
}

/// Answers `/block` after `delay` with what `reply` returns for the height.
fn node(
    delay: Duration,
    reply: impl Fn(u64) -> String + Send + Sync + 'static,
) -> (String, Arc<AtomicUsize>) {
    use std::io::{Read, Write};
    let listener = StdListener::bind("127.0.0.1:0").unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    let (calls, reply) = (Arc::new(AtomicUsize::new(0)), Arc::new(reply));
    let counter = calls.clone();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let (mut stream, reply) = (stream.unwrap(), reply.clone());
            let counter = counter.clone();
            std::thread::spawn(move || {
                let mut request = [0; 4096];
                let length = stream.read(&mut request).unwrap_or(0);
                let request = String::from_utf8_lossy(&request[..length]).into_owned();
                // Port scanners on a workstation also connect.
                if request.contains("/block?") {
                    counter.fetch_add(1, Ordering::Relaxed);
                }
                let height = request.split("height=").nth(1).unwrap_or("");
                let digits: String = height.chars().take_while(char::is_ascii_digit).collect();
                std::thread::sleep(delay);
                let body = reply(digits.parse().unwrap_or(0));
                let length = body.len();
                let _ = write!(
                    stream,
                    "HTTP/1.1 200 OK\r\nconnection: close\r\ncontent-length: {length}\r\n\r\n{body}"
                );
            });
        }
    });
    (url, calls)
}

fn found(height: u64) -> String {
    format!(r#"{{"result":{{"block_id":{{"hash":"{height}"}},"block":{{"data":{{"txs":[]}}}}}}}}"#)
}

fn block_search(query: &str) -> String {
    format!("/block_search?per_page=100&query={}", encoded(&format!("{query:?}")))
}

fn again() -> String {
    format!("/tx?hash=0x{}", json::hash(&tx(0, "again", vec![]).hash))
}

/// Before the node has answered, nobody knows how far the chain goes. A result
/// that stops at the index would look complete.
#[tokio::test(flavor = "multi_thread")]
async fn heights_above_the_index_are_an_error_while_the_tip_is_unknown() {
    let (_dir, port) = serve(&blocks(), FAST, &["http://127.0.0.1:1".into()], None).await;
    let query = encoded(r#""tx.height <= 9""#);
    let (status, body) = get(port, &format!("/tx_search?query={query}")).await;
    assert_eq!(status, 500, "{body}");
    assert_eq!(body["error"]["data"], "heights 5..=9 are not indexed, the last indexed height is 4");
}

/// The node reports the highest height it can serve, which is one below its
/// newest block. A search that asks for that block must not end before it.
#[tokio::test(flavor = "multi_thread")]
async fn the_newest_block_of_the_chain_is_not_left_out_silently() {
    let (_dir, port) = serve(&blocks(), FAST, &["http://127.0.0.1:1".into()], Some(4)).await;
    let query = encoded(r#""tx.height <= 5""#);
    let (status, body) = get(port, &format!("/tx_search?query={query}")).await;
    assert_eq!(status, 500, "{body}");
    assert_eq!(body["error"]["data"], "heights 5..=5 are not indexed, the last indexed height is 4");
}

/// Clients poll for what comes after the newest height they have seen.
#[tokio::test(flavor = "multi_thread")]
async fn polling_above_the_newest_indexed_height_finds_nothing_yet() {
    for latest in [Some(4), None] {
        let (_dir, port) =
            serve(&blocks(), FAST, &["http://127.0.0.1:1".into()], latest).await;
        for (method, query) in [("tx_search", "tx.height>4"), ("block_search", "block.height>4")] {
            let query = encoded(&format!("{query:?}"));
            let (status, body) = get(port, &format!("/{method}?query={query}")).await;
            assert_eq!(status, 200, "{method}, latest {latest:?}: {body}");
            assert_eq!(body["result"]["total_count"], "0");
        }
        // A named height that is not indexed is still an error.
        let query = encoded(r#""tx.height>4 AND tx.height<=5""#);
        let (status, body) = get(port, &format!("/tx_search?query={query}")).await;
        assert_eq!(status, 500, "latest {latest:?}: {body}");
    }
}

/// Two servers that do not answer share the time of one search.
#[tokio::test(flavor = "multi_thread")]
async fn waiting_for_the_node_ends_with_the_search_time() {
    let ((_a, first), (_b, second)) = (silent(), silent());
    let limits = Limits { search_time: Duration::from_secs(2), ..FAST };
    let (_dir, port) = serve(&blocks(), limits, &[first, second], Some(4)).await;
    for target in [block_search("block.height = 1"), format!("{}&prove=true", again())] {
        let start = Instant::now();
        assert_eq!(get(port, &target).await.0, 500);
        let took = start.elapsed();
        assert!(took < Duration::from_secs(3), "{target} took {took:?}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn a_proof_is_not_fetched_after_the_deadline() {
    let (url, calls) = fake_node(&["again", "t3"]);
    let limits = Limits { search_time: Duration::ZERO, ..FAST };
    let (_dir, port) = serve(&blocks(), limits, &[url], Some(4)).await;
    let (status, body) = get(port, &format!("{}&prove=true", again())).await;
    assert_eq!((status, &body["error"]["data"]), (500, &"context deadline exceeded".into()));
    assert_eq!(calls.load(Ordering::Relaxed), 0);
}

/// A lookup reads a few keys. With a proof it waits for the node, so then it
/// needs a place like any search.
#[tokio::test(flavor = "multi_thread")]
async fn a_lookup_does_not_wait_for_searches() {
    let (_listener, url) = silent();
    let limits = Limits { searches: 1, search_time: Duration::from_secs(3), ..FAST };
    let (_dir, port) = serve(&blocks(), limits, &[url], Some(4)).await;
    let held =
        tokio::spawn(async move { get(port, &block_search("block.height = 1")).await });
    tokio::time::sleep(Duration::from_millis(200)).await;
    let start = Instant::now();
    let (status, body) = get(port, &again()).await;
    let took = start.elapsed();
    assert_eq!((status, &body["result"]["height"]), (200, &"3".into()), "{body}");
    assert!(took < Duration::from_millis(1500), "the lookup waited {took:?}");
    assert!(!held.is_finished());
    let start = Instant::now();
    assert_eq!(get(port, &format!("{}&prove=true", again())).await.0, 500);
    assert!(start.elapsed() > Duration::from_secs(1), "a proof did not wait for a place");
    held.await.unwrap();
}

#[tokio::test(flavor = "multi_thread")]
async fn a_client_that_leaves_ends_its_search() {
    let (url, calls) = node(Duration::from_millis(100), found);
    let limits = Limits { searches: 1, search_time: Duration::from_secs(30), ..FAST };
    let many: Vec<_> = (1..=80)
        .map(|height| BlockRecord {
            height,
            hash: [height as u8; 32],
            parent_hash: [height as u8 - 1; 32],
            txs: vec![],
            ..blocks()[0].clone()
        })
        .collect();
    let (_dir, port) = serve(&many, limits, &[url], Some(80)).await;

    // This page takes eight seconds.
    let mut stream = TcpStream::connect(("127.0.0.1", port)).await.unwrap();
    let target = block_search("block.height > 0");
    let request = format!("GET {target} HTTP/1.1\r\nhost: x\r\n\r\n");
    stream.write_all(request.as_bytes()).await.unwrap();
    while calls.load(Ordering::Relaxed) < 2 {
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    drop(stream);

    // Its place is free again long before that.
    let start = Instant::now();
    let query = format!("/event_search?filter={}", encoded("{}"));
    assert_eq!(get(port, &query).await.0, 200);
    let took = start.elapsed();
    assert!(took < Duration::from_secs(3), "the place was free after {took:?}");
    let seen = calls.load(Ordering::Relaxed);
    assert!(seen < 40, "{seen} blocks were read for a client that left");
    tokio::time::sleep(Duration::from_millis(500)).await;
    assert_eq!(calls.load(Ordering::Relaxed), seen);
}

#[tokio::test(flavor = "multi_thread")]
async fn surplus_searches_wait_for_a_free_place() {
    let (url, _) = node(Duration::from_millis(300), found);
    let limits = Limits { searches: 1, search_time: Duration::from_secs(5), ..FAST };
    let (_dir, port) = serve(&blocks(), limits, &[url], Some(4)).await;
    let search = |height: u64| async move {
        get(port, &block_search(&format!("block.height = {height}"))).await
    };
    let (a, b, c) = tokio::join!(search(1), search(2), search(3));
    for (height, (status, body)) in [(1, a), (2, b), (3, c)] {
        assert_eq!(status, 200, "{body}");
        assert_eq!(body["result"]["blocks"][0]["block_id"]["hash"], height.to_string());
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn blocks_come_from_the_first_node_that_has_them() {
    // The first node has pruned heights below 3 and fails at height 4.
    let (pruned, _) = node(Duration::ZERO, |height| match height {
        1 | 2 => r#"{"error":{"code":-32603,"message":"Internal error","data":"height 1 is not available, lowest height is 3"}}"#.into(),
        4 => r#"{"error":{"code":-32603,"message":"Internal error","data":"disk"}}"#.into(),
        _ => found(height),
    });
    let (archive, archive_calls) = node(Duration::ZERO, |height| match height {
        // A null block means that the node knows only the height.
        1 => r#"{"result":{"block_id":{"hash":""},"block":null}}"#.into(),
        4 => "not JSON".into(),
        _ => found(height),
    });
    let (_dir, port) = serve(&blocks(), FAST, &[pruned, archive], Some(4)).await;

    // Height 1 is gone everywhere. It is left out and still counted, as in Go.
    let (status, body) = get(port, &block_search("block.height <= 3")).await;
    assert_eq!(status, 200, "{body}");
    let hashes: Vec<_> = body["result"]["blocks"]
        .as_array()
        .unwrap()
        .iter()
        .map(|b| b["block_id"]["hash"].as_str().unwrap())
        .collect();
    assert_eq!(hashes.len(), 2);
    assert!(hashes.contains(&"2") && hashes.contains(&"3"));
    assert_eq!(body["result"]["total_count"], "3");
    assert_eq!(archive_calls.load(Ordering::Relaxed), 2);

    // A failure is not a missing block.
    let (status, body) = get(port, &block_search("block.height = 4")).await;
    assert_eq!((status, &body["error"]["code"]), (500, &Value::from(-32603)));
}

#[tokio::test(flavor = "multi_thread")]
async fn errors_name_their_cause_and_are_not_cached() {
    let (_dir, port) = serve(&blocks(), FAST, &["http://127.0.0.1:1".into()], Some(4)).await;
    let (status, head, body) = send(port, "GET", "/tx?hash=0x1", "").await;
    let why = "error converting http params to arguments: encoding/hex: odd length hex string";
    let reply: Value = serde_json::from_str(&body).unwrap();
    assert_eq!((status, &reply["id"]), (500, &Value::from(-1)));
    assert_eq!(reply["error"], serde_json::json!({
        "code": -32602, "message": "Invalid params", "data": why
    }));
    assert!(!head.contains("cache-control"));

    let call = r#"{"id":-7.9,"method":"tx","params":{"hash":5}}"#;
    let (status, body) = post(port, call).await;
    // Go drops the fraction of an ID.
    assert_eq!((status, &body["id"]), (200, &Value::from(-7)));
    let data = body["error"]["data"].as_str().unwrap();
    assert!(data.starts_with("error converting json params to arguments: "), "{data}");

    // The node is down.
    let (status, head, body) = send(port, "GET", &format!("{}&prove=true", again()), "").await;
    assert_eq!(status, 500);
    assert!(body.contains("block 3: ") && !head.contains("cache-control"), "{body}");

    // One failed call keeps a batch out of caches.
    let hash = {
        use base64::Engine as _;
        base64::prelude::BASE64_STANDARD.encode(tx(0, "again", vec![]).hash)
    };
    let good = format!(r#"{{"id":1,"method":"tx","params":{{"hash":"{hash}"}}}}"#);
    let bad = r#"{"id":2,"method":"tx","params":{"hash":"AAEC"}}"#;
    let (_, head, _) = send(port, "POST", "/", &format!("[{good},{good}]")).await;
    assert!(head.contains("cache-control"));
    let (_, head, _) = send(port, "POST", "/", &format!("[{good},{bad}]")).await;
    assert!(!head.contains("cache-control"));
}
