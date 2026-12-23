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

async fn listen(router: Router) -> String {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = listener.local_addr().unwrap().to_string();
    tokio::spawn(async move { axum::serve(listener, router).await });
    address
}

/// The memory that this process holds, in MiB.
fn memory() -> usize {
    let status = std::fs::read_to_string("/proc/self/status").unwrap();
    let line = status.lines().find(|l| l.starts_with("VmRSS")).unwrap();
    line.split_whitespace().nth(1).unwrap().parse::<usize>().unwrap() / 1024
}

/// The recorded node, the service, and the address of the service.
async fn start(
    bft: HashMap<String, Value>,
    tip: u64,
    limits: ServerLimits,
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
    let go = Router::new().route("/", post(replay)).with_state(node.clone());
    let url = format!("http://{}", listen(go).await);
    let backend = tokio::task::spawn_blocking(move || GoNode::connect(&url));
    let backend = Arc::new(backend.await.unwrap().unwrap());
    let api = Arc::new(EthApi::new(backend, Limits::default()).await.unwrap());
    let server = Arc::new(Server::new(api, limits));
    let address = listen(routes(server.clone())).await;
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
    let tip = all.first + all.count - 1;
    let (_, server, _) = start(all.bft, tip, ServerLimits::default()).await;
    let mut wrong = vec![];
    for case in all.cases {
        let got = match server.api.call(&case.method, &case.params).await {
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
        ]),
    )
    .await;
    let got = got.as_array().unwrap();
    assert_eq!(got.len(), 4, "a notification gets no reply");
    assert_eq!(got[0]["result"], "0x1af4");
    assert_eq!((&got[1]["id"], &got[1]["error"]["code"]), (&json!("b"), &json!(-32601)));
    assert_eq!(got[2]["error"]["code"], -32602);
    assert_eq!((&got[3]["id"], &got[3]["result"]), (&json!(4), &json!("6900")));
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

    let call = json!({"id": 1, "method": "eth_chainId"});
    let got = ask(&at, json!([call, call, call, call])).await;
    assert_eq!(got["error"]["message"], "batch too large");
    let got = ask(&at, json!([call, call, call, 5])).await;
    assert_eq!(got["error"]["message"], "batch too large");

    let long = json!({"id": 1, "method": "eth_getTransactionByHash",
        "params": ["0x12"]});
    let got = ask(&at, json!([long, long, call])).await;
    assert_eq!(got[2]["error"]["message"], "response too large");

    for bad in ["", "{", "[]", "7", "[7]"] {
        let (status, body) = send(&at, bad.into()).await;
        let reply: Value = serde_json::from_str(&body).unwrap();
        assert_eq!(status, 200);
        assert!(reply["error"]["code"].is_i64(), "{bad:?}: {reply}");
    }
}

#[tokio::test]
async fn filters_report_each_block_once() {
    let all = recorded();
    let (first, last) = (all.first, all.first + all.count - 1);
    let (node, server, _) =
        start(all.bft, first, ServerLimits::default()).await;
    let api = &server.api;
    let no = json!([]);
    let mut ids = vec![];
    for (method, params) in [
        ("eth_newBlockFilter", json!([])),
        ("eth_newPendingTransactionFilter", json!([])),
        ("eth_newFilter", json!([{}])),
    ] {
        ids.push(api.call(method, &params).await.unwrap());
    }
    for id in &ids {
        let got = api.call("eth_getFilterChanges", &json!([id])).await;
        assert_eq!(got.unwrap(), no, "nothing is new yet");
    }

    node.tip.store(last, Ordering::SeqCst);
    let (mut hashes, mut txs) = (vec![], vec![]);
    for height in first + 1..=last {
        let params = json!([crate::tx::hex_u64(height), false]);
        let block = api.call("eth_getBlockByNumber", &params).await.unwrap();
        hashes.push(block["hash"].clone());
        txs.extend(block["transactions"].as_array().unwrap().clone());
    }
    let range = json!([{
        "fromBlock": crate::tx::hex_u64(first + 1),
        "toBlock": crate::tx::hex_u64(last),
    }]);
    let logs = api.call("eth_getLogs", &range).await.unwrap();
    assert!(!txs.is_empty() && logs != no, "the recording has both");
    for (id, new) in ids.iter().zip([json!(hashes), json!(txs), logs]) {
        // Two polls at once, as from a client that retries.
        let params = json!([id]);
        let (a, b) = futures::join!(
            api.call("eth_getFilterChanges", &params),
            api.call("eth_getFilterChanges", &params)
        );
        let mut got = [a.unwrap(), b.unwrap()];
        got.sort_by_key(|v| v.as_array().unwrap().len());
        assert_eq!(got, [no.clone(), new]);
    }

    let gone = api.call("eth_uninstallFilter", &json!([ids[0]])).await;
    assert_eq!(gone.unwrap(), json!(true));
    let gone = api.call("eth_getFilterChanges", &json!([ids[0]])).await;
    assert!(gone.unwrap_err().message.contains("not found"));
    for _ in 0..Limits::default().filters - 2 {
        api.call("eth_newBlockFilter", &no).await.unwrap();
    }
    assert!(api.call("eth_newBlockFilter", &no).await.is_err());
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
        let call = json!({"id": topic, "method": "eth_subscribe",
            "params": [topic]});
        ws.send(Message::text(call.to_string())).await.unwrap();
    }
    let call = json!({"id": "other", "method": "eth_chainId"});
    ws.send(Message::text(call.to_string())).await.unwrap();

    let mut got: HashMap<String, Vec<Value>> = HashMap::new();
    let wanted = (last - first) as usize;
    let run = async {
        while got.get("newHeads").map_or(0, Vec::len) < wanted {
            let message = ws.next().await.unwrap().unwrap();
            let Message::Text(text) = message else { continue };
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
    tokio::time::timeout(time, run).await.expect("all heads arrive");
    assert_eq!(names[&json!("0x1af4")], "other");
    for (i, head) in got["newHeads"].iter().enumerate() {
        let height = crate::tx::hex_u64(first + 1 + i as u64);
        let params = json!([height, false]);
        let block = api.call("eth_getBlockByNumber", &params).await.unwrap();
        for (key, value) in head.as_object().unwrap() {
            assert_eq!(value, &block[key], "{key} of {height}");
        }
    }
}

async fn a_log(
    api: &EthApi,
    first: u64,
    count: u64,
) -> nibiru_search_evm::Log {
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
        let (mut ws, _) =
            tokio_tungstenite::connect_async(url).await.unwrap();
        for id in 0..TOPICS {
            let call = json!({"id": id, "method": "eth_subscribe",
                "params": ["logs"]});
            ws.send(Message::text(call.to_string())).await.unwrap();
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
