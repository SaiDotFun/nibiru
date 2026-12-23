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
    let chain_id = blocks.first().map_or("test-1", |block| &block.chain_id);
    let evm = EvmIndex::open(dir.path().join("evm"), chain_id, 1).unwrap();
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
                let request =
                    String::from_utf8_lossy(&request[..length]).into_owned();
                counter.fetch_add(1, Ordering::Relaxed);
                let height = request.split("height=").nth(1).unwrap_or("");
                let digits: String =
                    height.chars().take_while(char::is_ascii_digit).collect();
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

/// A node at this height. It answers `/status` only.
fn at_height(tip: u64) -> String {
    let status = format!(
        r#"{{"result":{{"sync_info":{{"latest_block_height":"{tip}"}}}}}}"#
    );
    node(Duration::ZERO, move |_| status.clone()).0
}

fn found(height: u64) -> String {
    format!(
        r#"{{"result":{{"block_id":{{"hash":"{height}"}},"block":{{"data":{{"txs":[]}}}}}}}}"#
    )
}

fn block_search(query: &str) -> String {
    format!(
        "/block_search?per_page=100&query={}",
        encoded(&format!("{query:?}"))
    )
}

fn again() -> String {
    format!("/tx?hash=0x{}", json::hash(&tx(0, "again", vec![]).hash))
}

/// Before the node has answered, nobody knows how far the chain goes. A result
/// that stops at the index would look complete.
#[tokio::test(flavor = "multi_thread")]
async fn heights_above_the_index_are_an_error_while_the_tip_is_unknown() {
    let (_dir, port) =
        serve(&blocks(), FAST, &["http://127.0.0.1:1".into()], None).await;
    let query = encoded(r#""tx.height <= 9""#);
    let (status, body) = get(port, &format!("/tx_search?query={query}")).await;
    assert_eq!(status, 500, "{body}");
    assert_eq!(
        body["error"]["data"],
        "heights 5..=9 are not indexed, the last indexed height is 4"
    );
}

/// The node reports the highest height it can serve, which is one below its
/// newest block. A search that asks for that block must not end before it.
#[tokio::test(flavor = "multi_thread")]
async fn the_newest_block_of_the_chain_is_not_left_out_silently() {
    let (_dir, port) =
        serve(&blocks(), FAST, &["http://127.0.0.1:1".into()], Some(4)).await;
    let query = encoded(r#""tx.height <= 5""#);
    let (status, body) = get(port, &format!("/tx_search?query={query}")).await;
    assert_eq!(status, 500, "{body}");
    assert_eq!(
        body["error"]["data"],
        "heights 5..=5 are not indexed, the last indexed height is 4"
    );
}

/// Clients poll for what comes after the newest height they have seen.
#[tokio::test(flavor = "multi_thread")]
async fn polling_above_the_newest_indexed_height_finds_nothing_yet() {
    for latest in [Some(4), None] {
        let (_dir, port) =
            serve(&blocks(), FAST, &["http://127.0.0.1:1".into()], latest).await;
        for (method, query) in [
            ("tx_search", "tx.height>4"),
            ("block_search", "block.height>4"),
        ] {
            let query = encoded(&format!("{query:?}"));
            let (status, body) =
                get(port, &format!("/{method}?query={query}")).await;
            assert_eq!(status, 200, "{method}, latest {latest:?}: {body}");
            assert_eq!(body["result"]["total_count"], "0");
        }
        // A named height that is not indexed is still an error.
        let query = encoded(r#""tx.height>4 AND tx.height<=5""#);
        let (status, body) =
            get(port, &format!("/tx_search?query={query}")).await;
        assert_eq!(status, 500, "latest {latest:?}: {body}");
    }
}

/// Two servers that do not answer share the time of one search.
#[tokio::test(flavor = "multi_thread")]
async fn waiting_for_the_node_ends_with_the_search_time() {
    let ((_a, first), (_b, second)) = (silent(), silent());
    let limits = Limits {
        search_time: Duration::from_secs(2),
        ..FAST
    };
    let (_dir, port) = serve(&blocks(), limits, &[first, second], Some(4)).await;
    for target in [
        block_search("block.height = 1"),
        format!("{}&prove=true", again()),
    ] {
        let start = Instant::now();
        assert_eq!(get(port, &target).await.0, 500);
        let took = start.elapsed();
        assert!(took < Duration::from_secs(3), "{target} took {took:?}");
    }
}

/// Before the chain's height is known, a lookup asks the node for it.
#[tokio::test(flavor = "multi_thread")]
async fn a_lookup_names_the_time_limit_when_the_node_is_slow() {
    let (url, _) = node(Duration::from_secs(2), |_| "{}".into());
    let limits = Limits {
        search_time: Duration::from_millis(300),
        ..FAST
    };
    let (_dir, port) = serve(&blocks(), limits, &[url], None).await;
    let (status, body) =
        get(port, &format!("/tx?hash=0x{}", "00".repeat(32))).await;
    assert_eq!(
        (status, &body["error"]["data"]),
        (500, &"context deadline exceeded".into())
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn a_proof_is_not_fetched_after_the_deadline() {
    let (url, calls) = fake_node(&["again", "t3"]);
    let limits = Limits {
        search_time: Duration::ZERO,
        ..FAST
    };
    let (_dir, port) = serve(&blocks(), limits, &[url], Some(4)).await;
    let (status, body) = get(port, &format!("{}&prove=true", again())).await;
    assert_eq!(
        (status, &body["error"]["data"]),
        (500, &"context deadline exceeded".into())
    );
    assert_eq!(calls.load(Ordering::Relaxed), 0);
}

/// A lookup reads a few keys. With a proof it waits for the node, so then it
/// needs a place like any search.
#[tokio::test(flavor = "multi_thread")]
async fn a_lookup_does_not_wait_for_searches() {
    let (_listener, url) = silent();
    let limits = Limits {
        searches: 1,
        search_time: Duration::from_secs(3),
        ..FAST
    };
    let (_dir, port) = serve(&blocks(), limits, &[url], Some(4)).await;
    let held = tokio::spawn(async move {
        get(port, &block_search("block.height = 1")).await
    });
    tokio::time::sleep(Duration::from_millis(200)).await;
    let start = Instant::now();
    let (status, body) = get(port, &again()).await;
    let took = start.elapsed();
    assert_eq!(
        (status, &body["result"]["height"]),
        (200, &"3".into()),
        "{body}"
    );
    assert!(
        took < Duration::from_millis(1500),
        "the lookup waited {took:?}"
    );
    assert!(!held.is_finished());
    let start = Instant::now();
    assert_eq!(get(port, &format!("{}&prove=true", again())).await.0, 500);
    assert!(
        start.elapsed() > Duration::from_secs(1),
        "a proof did not wait for a place"
    );
    held.await.unwrap();
}

#[tokio::test(flavor = "multi_thread")]
async fn a_client_that_leaves_ends_its_search() {
    let (url, calls) = node(Duration::from_millis(100), found);
    let limits = Limits {
        searches: 1,
        search_time: Duration::from_secs(30),
        ..FAST
    };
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
    assert!(
        took < Duration::from_secs(3),
        "the place was free after {took:?}"
    );
    let seen = calls.load(Ordering::Relaxed);
    assert!(seen < 40, "{seen} blocks were read for a client that left");
    tokio::time::sleep(Duration::from_millis(500)).await;
    assert_eq!(calls.load(Ordering::Relaxed), seen);
}

#[tokio::test(flavor = "multi_thread")]
async fn surplus_searches_wait_for_a_free_place() {
    let (url, _) = node(Duration::from_millis(300), found);
    let limits = Limits {
        searches: 1,
        search_time: Duration::from_secs(5),
        ..FAST
    };
    let (_dir, port) = serve(&blocks(), limits, &[url], Some(4)).await;
    let search = |height: u64| async move {
        get(port, &block_search(&format!("block.height = {height}"))).await
    };
    let (a, b, c) = tokio::join!(search(1), search(2), search(3));
    for (height, (status, body)) in [(1, a), (2, b), (3, c)] {
        assert_eq!(status, 200, "{body}");
        assert_eq!(
            body["result"]["blocks"][0]["block_id"]["hash"],
            height.to_string()
        );
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn blocks_come_from_the_first_node_that_has_them() {
    // The first node has pruned heights below 3 and fails at height 4.
    let (pruned, _) = node(Duration::ZERO, |height| {
        match height {
        1 | 2 => r#"{"error":{"code":-32603,"message":"Internal error","data":"height 1 is not available, lowest height is 3"}}"#.into(),
        4 => r#"{"error":{"code":-32603,"message":"Internal error","data":"disk"}}"#.into(),
        _ => found(height),
    }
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
    assert_eq!(
        (status, &body["error"]["code"]),
        (500, &Value::from(-32603))
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn errors_name_their_cause_and_are_not_cached() {
    let (_dir, port) =
        serve(&blocks(), FAST, &["http://127.0.0.1:1".into()], Some(4)).await;
    let (status, head, body) = send(port, "GET", "/tx?hash=0x1", "").await;
    let why = "error converting http params to arguments: encoding/hex: odd length hex string";
    let reply: Value = serde_json::from_str(&body).unwrap();
    assert_eq!((status, &reply["id"]), (500, &Value::from(-1)));
    assert_eq!(
        reply["error"],
        serde_json::json!({
            "code": -32602, "message": "Invalid params", "data": why
        })
    );
    assert!(!head.contains("cache-control"));

    let call = r#"{"id":-7.9,"method":"tx","params":{"hash":5}}"#;
    let (status, body) = post(port, call).await;
    // Go drops the fraction of an ID.
    assert_eq!((status, &body["id"]), (200, &Value::from(-7)));
    let data = body["error"]["data"].as_str().unwrap();
    assert!(
        data.starts_with("error converting json params to arguments: "),
        "{data}"
    );

    // The node is down.
    let (status, head, body) =
        send(port, "GET", &format!("{}&prove=true", again()), "").await;
    assert_eq!(status, 500);
    assert!(
        body.contains("block 3: ") && !head.contains("cache-control"),
        "{body}"
    );

    // One failed call keeps a batch out of caches.
    let hash = {
        use base64::Engine as _;
        base64::prelude::BASE64_STANDARD.encode(tx(0, "again", vec![]).hash)
    };
    let good =
        format!(r#"{{"id":1,"method":"tx","params":{{"hash":"{hash}"}}}}"#);
    let bad = r#"{"id":2,"method":"tx","params":{"hash":"AAEC"}}"#;
    let (_, head, _) =
        send(port, "POST", "/", &format!("[{good},{good}]")).await;
    assert!(head.contains("cache-control"));
    let (_, head, _) = send(port, "POST", "/", &format!("[{good},{bad}]")).await;
    assert!(!head.contains("cache-control"));
}

/// The service last heard that the node can serve height 4, so that the chain
/// is at 5. It has grown to 7 since. A client that pages by height must not
/// take what is indexed for everything up to its bound.
#[tokio::test(flavor = "multi_thread")]
async fn a_bound_above_the_known_height_is_checked_with_the_node() {
    let searches = [
        format!("/tx_search?query={}", encoded(r#""tx.height <= 6""#)),
        format!(
            "/tx_search?query={}",
            encoded(r#""tx.height < 7 AND tx.height > 1""#)
        ),
        format!(
            "/tx_search?filter={}",
            encoded(r#"{"min_height":"1","max_height":"6"}"#)
        ),
        format!("/block_search?query={}", encoded(r#""block.height <= 6""#)),
    ];
    let error = "heights 5..=6 are not indexed, the last indexed height is 4";
    let (_dir, port) = serve(&blocks(), FAST, &[at_height(7)], Some(4)).await;
    for target in &searches {
        let (status, body) = get(port, target).await;
        assert_eq!(
            (status, &body["error"]["data"]),
            (500, &error.into()),
            "{target}: {body}"
        );
    }
    // Nobody can say whether these heights exist.
    for target in &searches {
        let (_dir, port) =
            serve(&blocks(), FAST, &["http://127.0.0.1:1".into()], Some(4))
                .await;
        let (status, body) = get(port, target).await;
        assert_eq!(
            (status, &body["error"]["data"]),
            (500, &error.into()),
            "{target}: {body}"
        );
    }
    // The chain has not grown, so the bound is open, as in Go.
    let (_dir, port) = serve(&blocks(), FAST, &[at_height(5)], Some(4)).await;
    let (status, body) = get(port, &searches[0]).await;
    // Four inclusions, but the one that is there twice counts once.
    assert_eq!(
        (status, &body["result"]["total_count"]),
        (200, &"3".into()),
        "{body}"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn a_lookup_behind_the_chain_names_the_missing_heights() {
    let missing = "/tx?hash=0x00";
    let node = ["http://127.0.0.1:1".to_string()];
    let (_dir, port) = serve(&blocks(), FAST, &node, Some(9)).await;
    let (status, body) = get(port, missing).await;
    let error = "heights 5..=9 are not indexed, the last indexed height is 4";
    assert_eq!((status, &body["error"]["data"]), (500, &error.into()));
    let (_dir, port) = serve(&blocks(), FAST, &node, Some(4)).await;
    let (_, body) = get(port, missing).await;
    assert_eq!(body["error"]["data"], "tx (00) not found");
    // Nobody knows how far the chain goes.
    let (_dir, port) = serve(&blocks(), FAST, &node, None).await;
    let (status, body) = get(port, missing).await;
    let why = body["error"]["data"].as_str().unwrap();
    assert_eq!(status, 500);
    assert!(why.contains("asking for the height of the chain"), "{why}");
}

/// The missing block can hold a later inclusion of the transaction.
#[tokio::test(flavor = "multi_thread")]
async fn a_transaction_is_not_cached_while_heights_are_missing() {
    let cached = |port| async move {
        let (status, head, _) = send(port, "GET", &again(), "").await;
        assert_eq!(status, 200);
        head.contains("cache-control")
    };
    let node = ["http://127.0.0.1:1".to_string()];
    let (_dir, port) = serve(&blocks(), FAST, &node, Some(4)).await;
    assert!(cached(port).await);
    let mut gap = blocks();
    gap.remove(1);
    let dir = tempfile::tempdir().unwrap();
    let port = listen(server(dir.path(), &gap, &blocks(), FAST, &node[0])).await;
    assert!(!cached(port).await);
    // Without a gap, only a transaction that succeeded stays as it is.
    let mut failed = blocks();
    failed[2].txs[0].code = 5;
    let (_dir, port) = serve(&failed, FAST, &node, Some(4)).await;
    assert!(!cached(port).await);
}

/// Four blocks, one with a transaction whose log has 8 MB.
fn large() -> Vec<BlockRecord> {
    let mut blocks = blocks();
    blocks[0].txs[1].log = "x".repeat(8 << 20);
    blocks
}

fn large_tx() -> String {
    format!("/tx?hash=0x{}", json::hash(&tx(1, "t1", vec![]).hash))
}

/// A client that asks for a large reply and reads it a little at a time.
async fn slow_client(port: u16) -> TcpStream {
    let socket = tokio::net::TcpSocket::new_v4().unwrap();
    socket.set_recv_buffer_size(4096).unwrap();
    let address = ([127, 0, 0, 1], port).into();
    let mut stream = socket.connect(address).await.unwrap();
    let request = format!("GET {} HTTP/1.1\r\nhost: x\r\n\r\n", large_tx());
    stream.write_all(request.as_bytes()).await.unwrap();
    // The reply has started.
    stream.read_exact(&mut [0; 100]).await.unwrap();
    stream
}

#[tokio::test(flavor = "multi_thread")]
async fn a_client_that_reads_slowly_is_cut_off() {
    let node = ["http://127.0.0.1:1".to_string()];
    let limits = Limits {
        reply_time: Duration::from_secs(1),
        ..FAST
    };
    let (_dir, port) = serve(&large(), limits, &node, Some(4)).await;
    let mut stream = slow_client(port).await;
    let start = Instant::now();
    // It keeps reading, so no single write takes long.
    let mut read = 0;
    let cut = loop {
        let mut part = [0; 20_000];
        match tokio::time::timeout(
            Duration::from_secs(3),
            stream.read(&mut part),
        )
        .await
        {
            Ok(Ok(0) | Err(_)) => break true,
            Ok(Ok(n)) => read += n,
            Err(_) => {}
        }
        if start.elapsed() > Duration::from_secs(8) {
            break false;
        }
        // The rest that is already in the socket comes quickly.
        if start.elapsed() < Duration::from_millis(1500) {
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
    };
    assert!(cut && read < 8 << 20, "read {read} bytes, cut off: {cut}");
    // A client that reads at once gets all of it.
    let (_dir, port) = serve(&large(), FAST, &node, Some(4)).await;
    assert_eq!(get(port, &large_tx()).await.0, 200);
}

#[tokio::test(flavor = "multi_thread")]
async fn finished_replies_share_a_limit() {
    let node = ["http://127.0.0.1:1".to_string()];
    // The slow client must not run out of time before it leaves.
    let limits = Limits {
        searches: 1,
        reply_time: Duration::from_secs(60),
        ..FAST
    };
    let (_dir, port) = serve(&large(), limits, &node, Some(4)).await;
    // 8 of 12 MiB are taken as long as this client does not read.
    let slow = slow_client(port).await;
    let busy = "too many replies are being sent, try again";
    let search = format!("/tx_search?query={}", encoded(r#""tx.height = 1""#));
    for target in [large_tx(), search] {
        let (status, body) = get(port, &target).await;
        assert_eq!(
            (status, &body["error"]["data"]),
            (500, &busy.into()),
            "{target}"
        );
    }
    // Two results of one batch count together.
    let (_dir, free) = serve(&large(), limits, &node, Some(4)).await;
    let call =
        r#"{"id":1,"method":"tx_search","params":{"query":"tx.height = 1"}}"#;
    let (_, body) = post(free, &format!("[{call},{call}]")).await;
    assert!(body[0]["result"].is_object());
    assert_eq!(body[1]["error"]["data"], busy);
    // So do small ones, once their sum is large.
    let mut small = blocks();
    small[0].txs[1].log = "x".repeat(60 << 10);
    let limits = Limits {
        reply_bytes: 130 << 10,
        ..FAST
    };
    let (_dir, free) = serve(&small, limits, &node, Some(4)).await;
    let calls = vec![call; 6].join(",");
    let (_, body) = post(free, &format!("[{calls}]")).await;
    let sent = body
        .as_array()
        .unwrap()
        .iter()
        .filter(|r| r["result"].is_object())
        .count();
    // Two of them fill the limit, and one more is still too small to count.
    assert_eq!(sent, 3, "{sent} of 6 replies were sent");
    // Small replies and the only search place are free meanwhile.
    // Not `/health`: that also fails when the test itself takes 30 seconds.
    assert_eq!(get(port, "/coverage").await.0, 200);
    assert_eq!(get(port, &block_search("block.height = 9")).await.0, 500);
    assert_eq!(
        get(port, &format!("/event_search?filter={}", encoded("{}")))
            .await
            .0,
        200
    );
    // The share comes back when the client leaves.
    drop(slow);
    let end = Instant::now() + Duration::from_secs(5);
    while get(port, &large_tx()).await.0 != 200 {
        assert!(Instant::now() < end, "the share was not given back");
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
}

/// An index to which another process adds the last blocks: the first `left`
/// reads see `before`, later ones `after`.
struct Growing {
    before: Fjall,
    after: Fjall,
    left: Arc<AtomicUsize>,
}

impl Engine for Growing {
    type Snapshot = <Fjall as Engine>::Snapshot;

    fn snapshot(&self) -> nibiru_search_types::Result<Self::Snapshot> {
        let less = |left: usize| left.checked_sub(1);
        match self
            .left
            .fetch_update(Ordering::Relaxed, Ordering::Relaxed, less)
        {
            Ok(_) => self.before.snapshot(),
            Err(_) => self.after.snapshot(),
        }
    }

    fn commit(
        &self,
        _: Vec<nibiru_search_store::Entry>,
    ) -> nibiru_search_types::Result<()> {
        unreachable!("both indexes are complete")
    }

    fn table_bytes(
        &self,
        table: nibiru_search_store::Table,
    ) -> nibiru_search_types::Result<u64> {
        self.after.table_bytes(table)
    }
}

/// An API whose first `reads` see `before` and whose later reads see `blocks()`.
fn growing(dir: &Path, before: &[BlockRecord], reads: usize) -> Api<Growing> {
    let index = |name: &str, blocks: &[BlockRecord]| {
        let path = dir.join(name);
        Store::open_fjall(&path, 1 << 20)
            .unwrap()
            .append(blocks)
            .unwrap();
        Fjall::open(&path, 1 << 20).unwrap()
    };
    let left = Arc::new(AtomicUsize::new(usize::MAX));
    let engine = Growing {
        before: index("before", before),
        after: index("after", &blocks()),
        left: left.clone(),
    };
    let progress = Arc::new(Progress::default());
    progress.saw(4);
    let api = Api {
        store: Arc::new(Store::new(engine).unwrap()),
        evm: Arc::new(EvmIndex::open(dir.join("evm"), "test-1", 1).unwrap()),
        node: Node::new(
            vec!["http://127.0.0.1:1".into()],
            Duration::from_secs(1),
        ),
        progress,
        first_height: 1,
        max_lag: 1,
    };
    left.store(reads, Ordering::Relaxed);
    api
}

fn look_up(api: &Api<Growing>, tx: &TxRecord) -> (Value, bool) {
    let hash = format!("0x{}", json::hash(&tx.hash));
    let args = Args::from_uri(HashMap::from([("hash".into(), hash)]));
    let deadline = Instant::now() + Duration::from_secs(5);
    let (found, keep) = api.call("tx", &args, deadline, &|| Ok(())).unwrap();
    (serde_json::from_str(&found).unwrap(), keep)
}

/// The hash is read before the coverage. A block that is indexed in between
/// must not turn an existing transaction into one that does not exist.
#[test]
fn a_transaction_indexed_during_its_lookup_is_found() {
    let dir = tempfile::tempdir().unwrap();
    // Block 3 has the transaction. Two reads come before it: whether heights are
    // missing, and the hash.
    let api = growing(dir.path(), &blocks()[..2], 2);
    let (found, _) = look_up(&api, &tx(1, "t3", vec![]));
    assert_eq!(found["height"], "3");
}

/// "again" is at heights 1 and 3. Block 3 is missing when the lookup starts and
/// fills the gap before it ends, so the reply may be the inclusion at height 1.
#[test]
fn a_reply_from_an_index_with_a_gap_is_not_kept_when_the_gap_closes() {
    let mut gap = blocks();
    gap.remove(2);
    for (reads, height) in [(1, "3"), (2, "1")] {
        let dir = tempfile::tempdir().unwrap();
        let api = growing(dir.path(), &gap, reads);
        let (found, keep) = look_up(&api, &tx(0, "again", vec![]));
        assert_eq!((&found["height"], keep), (&height.into(), false));
    }
}

/// A block with real Ethereum transactions at height 1, and the Go node's
/// answers about them. `at` is its height on mainnet.
fn ethereum_block(at: u64) -> (BlockRecord, Value) {
    use base64::Engine as _;
    use sha2::Digest;
    let raw = include_str!("../../evm/testdata/mainnet.json");
    let all: Vec<Value> = serde_json::from_str(raw).unwrap();
    let found = all.into_iter().find(|b| b["height"] == at).unwrap();
    let record = |(index, t): (usize, &Value)| {
        let text = |name: &str| t[name].as_str().unwrap().to_string();
        let bytes = base64::prelude::BASE64_STANDARD
            .decode(text("bytes"))
            .unwrap();
        let attribute = |a: &Value| Attribute {
            key: a["key"].as_str().unwrap().into(),
            value: a["value"].as_str().unwrap().into(),
            index: a["index"].as_bool().unwrap(),
        };
        let event = |e: &Value| Event {
            kind: e["type"].as_str().unwrap().into(),
            attributes: e["attributes"]
                .as_array()
                .unwrap()
                .iter()
                .map(attribute)
                .collect(),
        };
        TxRecord {
            hash: sha2::Sha256::digest(&bytes).into(),
            code: t["code"].as_u64().unwrap() as u32,
            log: text("log"),
            gas_used: text("gas_used").parse().unwrap(),
            events: t["events"].as_array().unwrap().iter().map(event).collect(),
            bytes,
            ..tx(index as u32, "", vec![])
        }
    };
    let block = BlockRecord {
        chain_id: "cataclysm-1".into(),
        height: 1,
        time_unix_nanos: 0,
        hash: [1; 32],
        parent_hash: [0; 32],
        txs: found["txs"]
            .as_array()
            .unwrap()
            .iter()
            .enumerate()
            .map(record)
            .collect(),
        block_events: vec![],
    };
    (block, found)
}

#[tokio::test(flavor = "multi_thread")]
async fn a_transaction_comes_from_a_block_or_from_the_mempool() {
    let (block, included) = ethereum_block(51999951);
    let (_, waiting) = ethereum_block(51999953);
    let txs: Vec<_> = waiting["txs"]
        .as_array()
        .unwrap()
        .iter()
        .map(|tx| tx["bytes"].clone())
        .collect();
    let mempool = serde_json::json!({ "result": { "n_txs": "5", "txs": txs } })
        .to_string();
    let (url, _) = node(Duration::ZERO, move |_| mempool.clone());
    let (_dir, port) = serve(
        std::slice::from_ref(&block),
        FAST,
        std::slice::from_ref(&url),
        Some(1),
    )
    .await;
    let ask = |port, method: &str, hash: &str| {
        let body =
            format!(r#"{{"id":1,"method":"{method}","params":["{hash}"]}}"#);
        async move { post(port, &body).await.1 }
    };

    let known = included["go"]["transactions"].as_object().unwrap();
    assert_eq!(known.len(), 3);
    for (hash, want) in known {
        let mut want = want.clone();
        want["blockNumber"] = "0x1".into();
        want["blockHash"] = format!("0x{}", "01".repeat(32)).into();
        assert_eq!(
            ask(port, "eth_getTransactionByHash", hash).await["result"],
            want
        );
        let logs = &included["go"]["receipts"][hash]["logs"];
        assert_eq!(
            ask(port, "eth_getTransactionLogs", hash).await["result"],
            *logs
        );
    }
    // A waiting transaction has no block, and shows the price it offers.
    for (hash, want) in waiting["go"]["transactions"].as_object().unwrap() {
        let mut want = want.clone();
        want["gasPrice"] = want["maxFeePerGas"].clone();
        for field in ["blockHash", "blockNumber", "transactionIndex"] {
            want[field] = Value::Null;
        }
        assert_eq!(
            ask(port, "eth_getTransactionByHash", hash).await["result"],
            want
        );
    }
    let unknown = format!("0x{}", "11".repeat(32));
    let reply = ask(port, "eth_getTransactionByHash", &unknown).await;
    assert_eq!(reply.get("result"), Some(&Value::Null));

    // Without the node, null would be a guess. Included ones need no node.
    let (_dir, port) = serve(
        std::slice::from_ref(&block),
        FAST,
        &["http://127.0.0.1:1".into()],
        Some(1),
    )
    .await;
    let reply = ask(port, "eth_getTransactionByHash", &unknown).await;
    assert_eq!(reply["error"]["code"], -32000);
    assert!(
        reply["error"]["message"]
            .as_str()
            .unwrap()
            .contains("mempool"),
        "{reply}"
    );
    let (hash, _) = known.iter().next().unwrap();
    assert!(
        ask(port, "eth_getTransactionByHash", hash).await["result"].is_object()
    );

    // The hash may be in a block that is still missing. A waiting transaction is
    // found all the same.
    let (_dir, port) =
        serve(&blocks()[1..], FAST, std::slice::from_ref(&url), Some(4)).await;
    for method in ["eth_getTransactionByHash", "eth_getTransactionLogs"] {
        let message =
            ask(port, method, &unknown).await["error"]["message"].clone();
        assert_eq!(message, "heights 1..=1 are not indexed", "{method}");
    }
    let (hash, _) = waiting["go"]["transactions"]
        .as_object()
        .unwrap()
        .iter()
        .next()
        .unwrap();
    let reply = ask(port, "eth_getTransactionByHash", hash).await;
    assert_eq!(reply["result"]["hash"], **hash);
    assert_eq!(reply["result"]["blockHash"], Value::Null);

    // A node that answers too late is reported as the time limit.
    let (late, _) = node(Duration::from_secs(2), |_| {
        r#"{"result":{"txs":[]}}"#.into()
    });
    let limits = Limits {
        search_time: Duration::from_millis(300),
        ..FAST
    };
    let (_dir, port) =
        serve(std::slice::from_ref(&block), limits, &[late], Some(1)).await;
    let reply = ask(port, "eth_getTransactionByHash", &unknown).await;
    assert_eq!(reply["error"]["message"], "context deadline exceeded");
}
