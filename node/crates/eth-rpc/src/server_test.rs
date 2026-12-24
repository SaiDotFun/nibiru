//! Runs the service in front of a recorded Go node. `testdata/compare.py`
//! writes the recording: requests, the answers of Go's own Ethereum RPC, and
//! what its BFT RPC said meanwhile.

use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};

use futures::{SinkExt, StreamExt};
use nibiru_node_rpc::GoNode;
use serde::Deserialize;
use serde_json::json;
use tokio_tungstenite::tungstenite::Message;

use super::*;
use crate::api::Limits;

#[derive(Deserialize)]
struct Recorded {
    first: u64,
    count: u64,
    /// The highest block that a request is about.
    tip: u64,
    cases: Vec<Case>,
    bft: HashMap<String, Value>,
}

#[derive(Deserialize)]
struct Case {
    method: String,
    params: Value,
    go: Value,
    /// Why this service answers differently on purpose.
    #[serde(default)]
    differs: Option<String>,
}

fn recorded() -> Recorded {
    let json = include_str!("../testdata/recorded.json");
    serde_json::from_str(json).unwrap()
}

/// A Go node that knows only the recorded answers. Its chain ends at `tip`.
struct Replay {
    bft: HashMap<String, Value>,
    tip: AtomicU64,
}

async fn replay(State(node): State<Arc<Replay>>, body: String) -> String {
    let request: Value = serde_json::from_str(&body).unwrap();
    let key = json!([request["method"], request["params"]]).to_string();
    let tip = json!(node.tip.load(Ordering::SeqCst).to_string());
    let missing = json!({"error": {"code": -32603, "message": "not recorded",
        "data": format!("not recorded: {key}")}});
    let mut reply = node.bft.get(&key).cloned().unwrap_or(missing);
    if request["method"] == "status" {
        reply["result"]["sync_info"]["latest_block_height"] = tip;
    } else if request["params"]["path"] == "/eth.evm.v1.Query/Params" {
        reply["result"]["response"]["height"] = tip;
    }
    reply.to_string()
}

/// Asks `api` without a server in between.
async fn call(
    api: &EthApi,
    method: &str,
    params: &Value,
) -> crate::error::Result<Value> {
    let result = api.call(method, params).await?;
    Ok(serde_json::from_str(result.get()).unwrap())
}

/// Everything that can be served.
fn all_namespaces() -> Limits {
    let names = ["eth", "net", "web3", "txpool", "debug"];
    Limits {
        namespaces: names.map(String::from).to_vec(),
        ..Default::default()
    }
}

async fn listen(router: Router) -> String {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap().to_string();
    tokio::spawn(async move { axum::serve(listener, router).await });
    address
}

/// The memory that this process holds, in MiB.
fn memory() -> usize {
    let status = std::fs::read_to_string("/proc/self/status").unwrap();
    let line = status.lines().find(|l| l.starts_with("VmRSS")).unwrap();
    line.split_whitespace()
        .nth(1)
        .unwrap()
        .parse::<usize>()
        .unwrap()
        / 1024
}

/// The recorded node, the service, and the address of the service.
async fn start(
    bft: HashMap<String, Value>,
    tip: u64,
    limits: ServerLimits,
) -> (Arc<Replay>, Arc<Server>, String) {
    start_with(bft, tip, limits, all_namespaces()).await
}

async fn start_with(
    bft: HashMap<String, Value>,
    tip: u64,
    limits: ServerLimits,
    calls: Limits,
) -> (Arc<Replay>, Arc<Server>, String) {
    let bft = bft.into_iter().map(|(key, reply)| {
        // Sorts the keys of objects as `replay` does.
        let key: Value = serde_json::from_str(&key).unwrap();
        (key.to_string(), reply)
    });
    let node = Arc::new(Replay {
        bft: bft.collect(),
        tip: tip.into(),
    });
    let go = Router::new()
        .route("/", post(replay))
        .with_state(node.clone());
    let url = format!("http://{}", listen(go).await);
    let backend = tokio::task::spawn_blocking(move || GoNode::connect(&url));
    let backend = Arc::new(backend.await.unwrap().unwrap());
    let api = Arc::new(EthApi::new(backend, calls).await.unwrap());
    let server = Arc::new(Server::new(api, limits));
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap().to_string();
    tokio::spawn(accept(listener, server.clone(), std::future::pending()));
    (node, server, address)
}

/// Sends one HTTP request and returns the status and the body.
async fn send(address: &str, body: String) -> (u16, String) {
    let url = format!("http://{address}");
    let run = move || {
        let agent: ureq::Agent = ureq::Agent::config_builder()
            .http_status_as_error(false)
            .build()
            .into();
        let mut r = agent
            .post(&url)
            .content_type("application/json")
            .send(body)
            .unwrap();
        (r.status().as_u16(), r.body_mut().read_to_string().unwrap())
    };
    tokio::task::spawn_blocking(run).await.unwrap()
}

async fn ask(address: &str, body: Value) -> Value {
    let (status, text) = send(address, body.to_string()).await;
    assert_eq!(status, 200, "{text}");
    serde_json::from_str(&text).unwrap()
}

#[tokio::test]
async fn answers_like_go() {
    let all = recorded();
    // Those that the recorded Go node serves.
    let mut calls = all_namespaces();
    calls.namespaces.retain(|n| n != "txpool");
    let limits = ServerLimits::default();
    let (_, server, _) = start_with(all.bft, all.tip, limits, calls).await;
    let mut wrong = vec![];
    for case in all.cases {
        let got = match call(&server.api, &case.method, &case.params).await {
            Ok(result) => json!({ "result": result }),
            Err(error) => json!({ "error": error }),
        };
        let fine = match case.differs.as_deref() {
            None => got == case.go,
            Some("same error code, other text") => {
                got["error"]["code"] == case.go["error"]["code"]
            }
            Some(_) => got != case.go,
        };
        if !fine {
            wrong.push(format!(
                "{} {}\n  go   {}\n  rust {}\n  differs: {:?}",
                case.method, case.params, case.go, got, case.differs
            ));
        }
    }
    assert!(wrong.is_empty(), "{}", wrong.join("\n"));
}

#[tokio::test]
async fn a_bad_call_does_not_spoil_a_batch() {
    let all = recorded();
    let (_, _, at) = start(all.bft, all.first, ServerLimits::default()).await;
    let got = ask(
        &at,
        json!([
            {"jsonrpc": "2.0", "id": 1, "method": "eth_chainId"},
            {"jsonrpc": "2.0", "id": "b", "method": "eth_nope"},
            {"jsonrpc": "2.0", "method": "eth_chainId"},
            {"jsonrpc": "2.0", "id": 3, "method": "web3_sha3", "params": [1]},
            {"jsonrpc": "2.0", "id": 4, "method": "net_version", "params": []},
            7,
            {"id": 5, "method": "eth_chainId"},
            {"jsonrpc": "2.0", "id": null, "method": "eth_chainId"},
        ]),
    )
    .await;
    let got = got.as_array().unwrap();
    assert_eq!(got.len(), 7, "a notification gets no reply");
    for (at, id) in [(4, json!(null)), (5, json!(5))] {
        assert_eq!(got[at]["error"]["code"], -32600);
        assert_eq!(got[at]["id"], id);
    }
    assert_eq!(
        got[6],
        json!({"jsonrpc": "2.0", "id": null, "result": "0x1af4"})
    );
    assert_eq!(got[0]["result"], "0x1af4");
    assert_eq!(
        (&got[1]["id"], &got[1]["error"]["code"]),
        (&json!("b"), &json!(-32601))
    );
    assert_eq!(got[2]["error"]["code"], -32602);
    assert_eq!(
        (&got[3]["id"], &got[3]["result"]),
        (&json!(4), &json!("6900"))
    );
}

#[tokio::test]
async fn enforces_its_limits() {
    let all = recorded();
    let limits = ServerLimits {
        body: 1000,
        batch: 3,
        batch_response: 100,
        ..Default::default()
    };
    let (_, _, at) = start(all.bft, all.first, limits).await;
    let (status, _) = send(&at, " ".repeat(1001)).await;
    assert_eq!(status, 413);

    let call = json!({"jsonrpc": "2.0", "id": 1, "method": "eth_chainId"});
    let got = ask(&at, json!([call, call, call, call])).await;
    assert_eq!(got["error"]["message"], "batch too large");
    let got = ask(&at, json!([call, call, call, 5])).await;
    assert_eq!(got["error"]["message"], "batch too large");

    let long = json!({"jsonrpc": "2.0", "id": 1, "method": "eth_getTransactionByHash",
        "params": ["0x12"]});
    let got = ask(&at, json!([long, long, call])).await;
    assert_eq!(got[2]["error"]["message"], "response too large");

    for bad in ["", "{", "[]", "7", "[7]"] {
        let (status, body) = send(&at, bad.into()).await;
        let mut reply: Value = serde_json::from_str(&body).unwrap();
        assert_eq!(status, 200);
        if bad == "[7]" {
            reply = reply[0].take();
        }
        assert!(reply["error"]["code"].is_i64(), "{bad:?}: {reply}");
        assert_eq!(reply.get("id"), Some(&Value::Null), "{bad:?}");
    }
}

#[tokio::test]
async fn serves_only_the_namespaces_it_was_given() {
    let all = recorded();
    let limits = ServerLimits::default();
    let (_, server, at) =
        start_with(all.bft, all.first, limits, Limits::default()).await;
    let params = json!(["0x1"]);
    for method in ["debug_traceBlockByNumber", "txpool_status", "admin_x", ""] {
        let e = call(&server.api, method, &params).await.unwrap_err();
        assert_eq!(e.code, -32601);
    }
    // Load balancers look for a 200.
    let get = move || ureq::get(format!("http://{at}")).call().unwrap();
    let reply = tokio::task::spawn_blocking(get).await.unwrap();
    assert_eq!(reply.status(), 200);
}

#[tokio::test]
async fn a_stop_lets_running_requests_end() {
    use std::io::{Read, Write};
    let all = recorded();
    let limits = ServerLimits::default();
    let (_, server, _) = start(all.bft, all.first, limits).await;
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap();
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let stopped = async {
        let _ = stopped.await;
    };
    let ended = tokio::spawn(accept(listener, server.clone(), stopped));

    let url = format!("ws://{address}");
    let (mut socket, _) = tokio_tungstenite::connect_async(url).await.unwrap();
    let body = json!({"jsonrpc": "2.0", "id": 1, "method": "web3_sha3",
        "params": ["0x"]})
    .to_string();
    let head = format!(
        "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: {}\r\n\r\n",
        body.len()
    );
    let mut client = std::net::TcpStream::connect(address).unwrap();
    let time = Some(Duration::from_secs(20));
    client.set_read_timeout(time).unwrap();
    client.write_all(head.as_bytes()).unwrap();
    // The request runs once it holds a place. Its body is still missing.
    while server.requests.available_permits() == server.limits.requests {
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    stop.send(()).unwrap();
    while matches!(socket.next().await, Some(Ok(_))) {}
    assert!(!ended.is_finished(), "a request still runs");

    client.write_all(body.as_bytes()).unwrap();
    let read = move || {
        let mut reply = String::new();
        client.read_to_string(&mut reply).unwrap();
        reply
    };
    let reply = tokio::task::spawn_blocking(read).await.unwrap();
    assert!(reply.contains("0xc5d2460186f7233c"), "{reply}");
    let ended = tokio::time::timeout(Duration::from_secs(10), ended);
    ended.await.unwrap().unwrap();
}

#[tokio::test]
async fn one_server_answers_at_two_addresses() {
    let all = recorded();
    let limits = ServerLimits::default();
    let (_, server, _) = start(all.bft, all.first, limits.clone()).await;
    let (mut listeners, mut addresses) = (vec![], vec![]);
    for _ in 0..2 {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        addresses.push(listener.local_addr().unwrap().to_string());
        listeners.push(listener);
    }
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let stopped = async {
        let _ = stopped.await;
    };
    let api = server.api.clone();
    let ended = tokio::spawn(serve(listeners, api, limits, stopped));

    let call = |method: &str, params: Value| {
        json!({"jsonrpc": "2.0", "id": 1, "method": method,
            "params": params})
    };
    // A filter made at one address is known at the other.
    let made = ask(&addresses[0], call("eth_newBlockFilter", json!([]))).await;
    let gone = call("eth_uninstallFilter", json!([made["result"]]));
    assert_eq!(ask(&addresses[1], gone).await["result"], true);

    stop.send(()).unwrap();
    let ended = tokio::time::timeout(Duration::from_secs(10), ended);
    ended.await.unwrap().unwrap();
}

#[tokio::test]
async fn a_slow_reader_keeps_its_place() {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    let all = recorded();
    let limits = ServerLimits {
        requests: 1,
        ..Default::default()
    };
    let last = all.first + all.count - 1;
    let (_, _, at) = start(all.bft, last, limits).await;
    let logs = json!({"jsonrpc": "2.0", "id": 1, "method": "eth_getLogs",
        "params": [{"fromBlock": crate::tx::hex_u64(all.first)}]});
    // About 15 MB, more than the buffers of a connection hold.
    let body = json!(vec![logs; 700]).to_string();
    let mut slow = tokio::net::TcpStream::connect(&at).await.unwrap();
    let head = format!(
        "POST / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\
         Content-Length: {}\r\n\r\n",
        body.len()
    );
    slow.write_all((head + &body).as_bytes()).await.unwrap();
    let mut start = [0; 12];
    slow.read_exact(&mut start).await.unwrap();
    assert_eq!(&start, b"HTTP/1.1 200");

    let other = json!({"jsonrpc": "2.0", "id": 1, "method": "eth_chainId"});
    tokio::time::sleep(Duration::from_millis(300)).await;
    let (status, _) = send(&at, other.to_string()).await;
    assert_eq!(status, 503, "the reply still waits in memory");
    let mut rest = vec![];
    slow.read_to_end(&mut rest).await.unwrap();
    assert!(rest.len() > 10_000_000);
    assert_eq!(ask(&at, other).await["result"], "0x1af4");
}

/// Go answers `[]` for a range that ends above the newest block.
#[tokio::test]
async fn a_range_past_the_newest_block_ends_there() {
    let all = recorded();
    let last = all.first + all.count - 1;
    let limits = ServerLimits::default();
    let (_, server, _) = start(all.bft, last, limits).await;
    let logs = |from: u64, to: u64| {
        let range = json!([{"fromBlock": crate::tx::hex_u64(from),
            "toBlock": crate::tx::hex_u64(to)}]);
        let api = &server.api;
        async move { call(api, "eth_getLogs", &range).await.unwrap() }
    };
    let there = logs(all.first, last).await;
    assert!(!there.as_array().unwrap().is_empty());
    assert_eq!(logs(all.first, last + 50).await, there);
    assert_eq!(logs(last + 1, last + 50).await, json!([]));
}

#[tokio::test]
async fn filters_report_each_block_once() {
    let all = recorded();
    let (first, last) = (all.first, all.first + all.count - 1);
    let (node, server, _) = start(all.bft, first, ServerLimits::default()).await;
    let api = &server.api;
    let no = json!([]);
    let mut ids = vec![];
    for (method, params) in [
        ("eth_newBlockFilter", json!([])),
        ("eth_newPendingTransactionFilter", json!([])),
        ("eth_newFilter", json!([{}])),
    ] {
        ids.push(call(api, method, &params).await.unwrap());
    }
    for id in &ids {
        let got = call(api, "eth_getFilterChanges", &json!([id])).await;
        assert_eq!(got.unwrap(), no, "nothing is new yet");
    }

    node.tip.store(last, Ordering::SeqCst);
    let (mut hashes, mut txs) = (vec![], vec![]);
    for height in first + 1..=last {
        let params = json!([crate::tx::hex_u64(height), false]);
        let block = call(api, "eth_getBlockByNumber", &params).await.unwrap();
        hashes.push(block["hash"].clone());
        txs.extend(block["transactions"].as_array().unwrap().clone());
    }
    let range = json!([{
        "fromBlock": crate::tx::hex_u64(first + 1),
        "toBlock": crate::tx::hex_u64(last),
    }]);
    let logs = call(api, "eth_getLogs", &range).await.unwrap();
    assert!(!txs.is_empty() && logs != no, "the recording has both");
    for (id, new) in ids.iter().zip([json!(hashes), json!(txs), logs]) {
        // Two polls at once, as from a client that retries.
        let params = json!([id]);
        let (a, b) = futures::join!(
            call(api, "eth_getFilterChanges", &params),
            call(api, "eth_getFilterChanges", &params)
        );
        let mut got = [a.unwrap(), b.unwrap()];
        got.sort_by_key(|v| v.as_array().unwrap().len());
        assert_eq!(got, [no.clone(), new]);
    }

    let gone = call(api, "eth_uninstallFilter", &json!([ids[0]])).await;
    assert_eq!(gone.unwrap(), json!(true));
    let gone = call(api, "eth_getFilterChanges", &json!([ids[0]])).await;
    assert!(gone.unwrap_err().message.contains("not found"));
    for _ in 0..Limits::default().filters - 2 {
        call(api, "eth_newBlockFilter", &no).await.unwrap();
    }
    assert!(call(api, "eth_newBlockFilter", &no).await.is_err());
}

#[tokio::test]
async fn one_block_may_exceed_the_limit_on_logs() {
    let all = recorded();
    let (first, last) = (all.first, all.first + all.count - 1);
    let calls = Limits {
        logs: 5,
        ..Default::default()
    };
    let limits = ServerLimits::default();
    let (node, server, _) = start_with(all.bft, first, limits, calls).await;
    let api = &server.api;
    let id = call(api, "eth_newFilter", &json!([{}])).await.unwrap();
    node.tip.store(last, Ordering::SeqCst);
    for from in [first, first + 1] {
        let range = json!([{"fromBlock": crate::tx::hex_u64(from)}]);
        let e = call(api, "eth_getLogs", &range).await.unwrap_err();
        assert_eq!(e.message, "query returned more than 5 results");
    }
    // A poll reports it anyway, or the filter would never get past it.
    let mut found = 0;
    for _ in first..=last {
        let got = call(api, "eth_getFilterChanges", &json!([id])).await;
        found += got.unwrap().as_array().unwrap().len();
    }
    assert!(found > 5);
}

#[tokio::test]
async fn a_connection_holds_few_filters() {
    let all = recorded();
    let limits = ServerLimits::default();
    let (_, _, at) = start(all.bft, all.first, limits).await;
    let (mut ws, _) = tokio_tungstenite::connect_async(format!("ws://{at}"))
        .await
        .unwrap();
    let word = format!("0x{}", "ab".repeat(32));
    let topics = vec![vec![word; 1000]; 4];
    let mut refused = vec![];
    for id in 0..4 {
        let call = json!({"jsonrpc": "2.0", "id": id, "method": "eth_subscribe",
            "params": ["logs", {"topics": topics}]});
        ws.send(Message::text(call.to_string())).await.unwrap();
        let reply = loop {
            if let Message::Text(t) = ws.next().await.unwrap().unwrap() {
                break serde_json::from_str::<Value>(&t).unwrap();
            }
        };
        refused.push(reply["error"].is_object());
    }
    assert_eq!(refused, [false, false, true, true]);
}

/// The task may start late, after its channel dropped blocks.
#[tokio::test]
async fn blocks_dropped_before_the_first_one_still_arrive() {
    let all = recorded();
    let (first, last) = (all.first, all.first + all.count - 1);
    let limits = ServerLimits::default();
    let (node, server, _) = start(all.bft, first, limits).await;
    let mut source = server.api.subscribe();
    node.tip.store(last, Ordering::SeqCst);

    // Room for one block, so all but the last are dropped.
    let (small, blocks) = tokio::sync::broadcast::channel(1);
    for _ in first..last {
        small.send(source.recv().await.unwrap()).unwrap();
    }
    drop(small);
    let (heads, mut got) = tokio::sync::broadcast::channel(8);
    subscribe::run(blocks, Arc::downgrade(&server.api), heads).await;
    let mut numbers = vec![];
    while let Ok(head) = got.recv().await {
        let head = head.expect("each block can be read");
        let header: Value = serde_json::from_str(head.header.get()).unwrap();
        numbers.push(header["number"].clone());
    }
    let wanted = (first + 1..=last).map(|h| json!(crate::tx::hex_u64(h)));
    assert!(numbers.len() > 1);
    assert_eq!(numbers, wanted.collect::<Vec<_>>());
}

#[tokio::test]
async fn subscriptions_follow_the_chain() {
    let all = recorded();
    let (first, last) = (all.first, all.first + all.count - 1);
    let (node, server, at) =
        start(all.bft, first, ServerLimits::default()).await;
    let api = &server.api;
    let (mut ws, _) = tokio_tungstenite::connect_async(format!("ws://{at}"))
        .await
        .unwrap();
    let mut names = HashMap::new();
    for topic in ["newHeads", "logs", "newPendingTransactions"] {
        let ask = json!({"jsonrpc": "2.0", "id": topic, "method": "eth_subscribe",
            "params": [topic]});
        ws.send(Message::text(ask.to_string())).await.unwrap();
    }
    let ask = json!({"jsonrpc": "2.0", "id": "other", "method": "eth_chainId"});
    ws.send(Message::text(ask.to_string())).await.unwrap();

    let mut got: HashMap<String, Vec<Value>> = HashMap::new();
    let wanted = (last - first) as usize;
    let run = async {
        while got.get("newHeads").map_or(0, Vec::len) < wanted {
            let message = ws.next().await.unwrap().unwrap();
            let Message::Text(text) = message else {
                continue;
            };
            let m: Value = serde_json::from_str(&text).unwrap();
            if let Some(id) = m["id"].as_str() {
                names.insert(m["result"].clone(), id.to_string());
                if names.len() == 4 {
                    node.tip.store(last, Ordering::SeqCst);
                }
                continue;
            }
            assert_eq!(m["method"], "eth_subscription");
            let name = names[&m["params"]["subscription"]].clone();
            let result = m["params"]["result"].clone();
            got.entry(name).or_default().push(result);
        }
    };
    let time = Duration::from_secs(20);
    tokio::time::timeout(time, run)
        .await
        .expect("all heads arrive");
    assert_eq!(names[&json!("0x1af4")], "other");
    for (i, head) in got["newHeads"].iter().enumerate() {
        let height = crate::tx::hex_u64(first + 1 + i as u64);
        let params = json!([height, false]);
        let block = call(api, "eth_getBlockByNumber", &params).await.unwrap();
        for (key, value) in head.as_object().unwrap() {
            assert_eq!(value, &block[key], "{key} of {height}");
        }
    }
}

async fn a_log(api: &EthApi, first: u64, count: u64) -> nibiru_search_evm::Log {
    let filter = nibiru_search_evm::Filter {
        addresses: vec![],
        topics: vec![],
    };
    let range = (first, first + count - 1);
    let (logs, _) = api.scan_logs(range.0, range.1, &filter).await.unwrap();
    logs[0].clone()
}

/// Ten thousand subscriptions to all logs of a block with 3000 of them. Built
/// all at once, the messages would take 20 GB.
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn many_log_subscriptions_use_little_memory() {
    const SOCKETS: usize = 100;
    const TOPICS: usize = 100;
    let all = recorded();
    let (_, server, at) =
        start(all.bft, all.first, ServerLimits::default()).await;

    let mut clients = vec![];
    for _ in 0..SOCKETS {
        let url = format!("ws://{at}");
        let (mut ws, _) = tokio_tungstenite::connect_async(url).await.unwrap();
        for id in 0..TOPICS {
            let ask = json!({"jsonrpc": "2.0", "id": id, "method": "eth_subscribe",
                "params": ["logs"]});
            ws.send(Message::text(ask.to_string())).await.unwrap();
            while !ws.next().await.unwrap().unwrap().is_text() {}
        }
        clients.push(ws);
    }

    let log = nibiru_search_evm::Log {
        data: vec![7; 256],
        ..a_log(&server.api, all.first, all.count).await
    };
    let json = nibiru_search_evm::rpc::log_json(&log).to_string();
    let json = RawValue::from_string(json).unwrap();
    let head = subscribe::Head {
        header: RawValue::from_string("{}".into()).unwrap(),
        txs: vec![],
        logs: vec![(log, json); 3000],
        bloom: nibiru_search_evm::Bloom([0; 256]),
    };
    let before = memory();
    server.heads.send(Some(Arc::new(head))).ok().unwrap();
    let mut most = before;
    // The clients take some messages and then stop reading.
    for ws in &mut clients {
        for _ in 0..20 {
            ws.next().await.unwrap().unwrap();
        }
        most = most.max(memory());
    }
    tokio::time::sleep(Duration::from_secs(1)).await;
    most = most.max(memory());
    println!("{before} MiB before the block, at most {most} MiB after");
    assert!(most - before < 200, "{before} MiB, then {most} MiB");
}
