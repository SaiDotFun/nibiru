//! Sends the same messages to a live Go node and to this server in front of
//! it. They need `go`.

use std::collections::BTreeMap;
use std::net::TcpStream;

use serde_json::{json, Value};
use tungstenite::{Message, WebSocket};

use super::*;
use crate::go_node::tests::GoProcess;
use crate::go_node::GoNode;
use crate::server::tests::start;
use crate::server::Config;

pub(crate) struct Client(WebSocket<TcpStream>);

impl Client {
    pub(crate) fn connect(address: &str) -> Self {
        let stream = TcpStream::connect(address).unwrap();
        let limit = Some(Duration::from_secs(20));
        stream.set_read_timeout(limit).unwrap();
        let url = format!("ws://{address}/websocket");
        Self(tungstenite::client(url, stream).unwrap().0)
    }

    pub(crate) fn send(&mut self, text: &str) {
        self.0.send(Message::text(text)).unwrap();
    }

    pub(crate) fn receive(&mut self) -> String {
        loop {
            match self.0.read().unwrap() {
                Message::Text(text) => return text.to_string(),
                Message::Close(why) => panic!("closed: {why:?}"),
                _ => {}
            }
        }
    }

    pub(crate) fn ask(&mut self, text: &str) -> String {
        self.send(text);
        self.receive()
    }
}

pub(crate) fn call(id: Value, method: &str, params: Value) -> String {
    let call = json!({
        "jsonrpc": "2.0", "id": id, "method": method, "params": params,
    });
    call.to_string()
}

#[test]
fn answers_and_sends_events_as_the_go_node() {
    let go = GoProcess::start();
    let go_address = go.url.strip_prefix("http://").unwrap().to_string();
    let rust_address = start(&go.url, Config::default());
    let mut clients =
        [Client::connect(&go_address), Client::connect(&rust_address)];

    let sub = |id, query: &str| {
        call(json!(id), "subscribe", json!({ "query": query }))
    };
    let transfer = "app.creator = 'Cosmoshi Netowoko'";
    let by_type = json!({ "any": [{ "type": "app" }] });
    let mut messages = vec![
        // One answer for each, in order.
        call(json!(1), "health", json!({})),
        call(json!("a<"), "block", json!({ "height": "2" })),
        call(json!(2), "block", json!(["2"])),
        call(json!(3), "block", json!({ "height": "x" })),
        call(json!(4), "block", json!({ "height": "1000" })),
        call(json!(5), "nothing", json!({})),
        call(json!(6), "tx_search", json!({ "query": "tx.height>3" })),
        r#"{"jsonrpc":"2.0","id":7,"method":"health"} trailing"#.into(),
        call(json!(8), "subscribe", json!({})),
        call(json!(8), "subscribe", json!({ "query": 5 })),
        call(json!(8), "subscribe", json!({ "query": "" })),
        call(json!(8), "subscribe", json!({ "filter": {} })),
        call(json!(8), "subscribe", json!({ "filter": { "any": [{}] } })),
        call(
            json!(8),
            "subscribe",
            json!({ "query": "a.b", "slim": true }),
        ),
        call(
            json!(8),
            "subscribe",
            json!({ "query": "a.b='x'", "slim": true }),
        ),
        call(
            json!(8),
            "subscribe",
            json!({ "query": "a.b='x'", "filter": { "blocks": true } }),
        ),
        sub(8, "a.b ="),
        call(json!(9), "unsubscribe", json!({ "query": "a.b = 'x'" })),
        call(json!(9), "unsubscribe_all", json!({})),
        // The active ones. Go allows five per client.
        sub(10, "tm.event = 'NewBlock'"),
        sub(10, "tm.event='NewBlock'"),
        sub(11, "tm.event='Tx' AND tx.height > 1"),
        call(
            json!("slim"),
            "subscribe",
            json!({
                "query": format!("tm.event = 'Tx' AND {transfer}"),
                "slim": true,
            }),
        ),
        call(json!("slim"), "subscribe", json!({ "query": "a.b = 'x'" })),
        call(json!(10), "subscribe", json!({ "filter": by_type.clone() })),
        call(json!("live"), "subscribe", json!({ "filter": by_type })),
        sub(12, "tm.event = 'Vote'"),
        sub(13, "tm.event = 'Lock'"),
        call(
            json!(14),
            "unsubscribe",
            json!({ "query": "tm.event='Vote'" }),
        ),
        // Every other message of a block, without events of the rounds.
        sub(
            15,
            "tm.event = 'NewBlockHeader' OR tm.event = 'NewBlockEvents' \
                 OR tm.event = 'NewBlockHeaderSlim' \
                 OR tm.event = 'ValidatorSetUpdates'",
        ),
    ];
    // Neither answers these.
    let silent = [
        r#"{"jsonrpc":"2.0","method":"health"}"#,
        r#"{"jsonrpc":"2.0","method":"subscribe","params":["a.b='x'"]}"#,
    ];
    messages.push(call(json!(16), "health", json!([])));
    for text in silent {
        clients.iter_mut().for_each(|client| client.send(text));
    }
    for text in &messages {
        let [go, rust] = clients.each_mut().map(|client| client.ask(text));
        assert_eq!(go, rust, "for {text}");
    }

    // Two transactions, one of which changes the validators.
    let key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=";
    let mut control = Client::connect(&go_address);
    for tx in [format!("val=ed25519!{key}!3"), "ws=<1>".into()] {
        use base64::{prelude::BASE64_STANDARD, Engine};
        let params = json!({ "tx": BASE64_STANDARD.encode(tx) });
        let sent = control.ask(&call(json!(1), "broadcast_tx_commit", params));
        assert_eq!(sent.matches(r#""code":0"#).count(), 2, "{sent}");
    }
    // Frames of one subscription keep their order. The relays of different
    // subscriptions run side by side.
    let [go, rust] = clients.each_mut().map(|client| {
        let mut frames = BTreeMap::<String, Vec<Value>>::new();
        while frames.get("11").map_or(0, Vec::len) < 2
            || frames.get("10").map_or(0, Vec::len) < 2
            || frames.get("\"slim\"").map_or(0, Vec::len) < 2
            || frames.get("\"live\"").map_or(0, Vec::len) < 2
            || frames.get("15").map_or(0, Vec::len) < 7
        {
            let frame: Value = serde_json::from_str(&client.receive()).unwrap();
            let id = frame["id"].to_string();
            frames.entry(id).or_default().push(frame);
        }
        // Later blocks may have come for one client and not yet the other.
        frames.get_mut("10").unwrap().truncate(2);
        frames.get_mut("15").unwrap().truncate(7);
        frames
    });
    assert_eq!(
        go.keys().collect::<Vec<_>>(),
        rust.keys().collect::<Vec<_>>()
    );
    for (id, frames) in &go {
        for (go, rust) in frames.iter().zip(&rust[id]) {
            assert_eq!(go, rust, "subscription {id}");
        }
        assert_eq!(frames.len(), rust[id].len(), "subscription {id}");
    }
}

#[test]
fn ends_a_connection_on_a_long_message() {
    let go = GoProcess::shared();
    let config = Config {
        subscriptions_per_client: 1,
        ..Config::default()
    };
    let address = start(&go.url, config);
    let mut client = Client::connect(&address);
    let sub = |query| call(json!(1), "subscribe", json!({ "query": query }));
    assert!(client.ask(&sub("a.b='x'")).contains(r#""result":{}"#));
    let refused = client.ask(&sub("a.b='y'"));
    assert!(
        refused.contains("max_subscriptions_per_client"),
        "{refused}"
    );
    // The place comes back with the end of the subscription.
    let end = call(json!(1), "unsubscribe_all", json!({}));
    assert!(client.ask(&end).contains(r#""result":{}"#));
    assert!(client.ask(&sub("a.b='y'")).contains(r#""result":{}"#));

    // The server may close before it has read everything.
    let _ = client.0.send(Message::text(" ".repeat(1_000_001)));
    assert!(client.0.read().is_err());
}

#[test]
fn limits_connections_and_idle_clients() {
    use std::io::Read;

    let mut config = Config::default();
    config.http.connections = 1;
    config.http.client_time = Duration::from_millis(500);
    let address = start(&GoProcess::shared().url, config);

    // A silent client loses its place.
    let mut idle = TcpStream::connect(&address).unwrap();
    let limit = Some(Duration::from_secs(20));
    idle.set_read_timeout(limit).unwrap();
    assert_eq!(idle.read(&mut [0]).unwrap(), 0);

    // A WebSocket keeps its place, for longer than a silent client could.
    let mut client = Client::connect(&address);
    let health = call(json!(1), "health", json!({}));
    let (sender, receiver) = std::sync::mpsc::channel();
    let waiting = std::thread::spawn(move || {
        Client::connect(&address);
        sender.send(()).unwrap();
    });
    let time = Duration::from_millis(1500);
    assert!(
        receiver.recv_timeout(time).is_err(),
        "the limit is not kept"
    );
    assert!(client.ask(&health).contains(r#""result":{}"#));
    drop(client);
    receiver.recv_timeout(Duration::from_secs(20)).unwrap();
    waiting.join().unwrap();
}

#[test]
fn tells_subscribers_that_the_node_stops() {
    let node = GoNode::connect(&GoProcess::shared().url).unwrap();
    let server = Server::new(Arc::new(node), None, Config::default());
    let runtime = tokio::runtime::Runtime::new().unwrap();
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0");
    let listener = runtime.block_on(listener).unwrap();
    let address = listener.local_addr().unwrap().to_string();
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let serving = runtime.spawn(server.serve_until(listener, async {
        let _ = stopped.await;
    }));

    let mut quiet = Client::connect(&address);
    let mut client = Client::connect(&address);
    // No event matches these.
    for id in ["a", "b"] {
        let query = json!({ "query": format!("a.b='{id}'") });
        let answer = client.ask(&call(json!(id), "subscribe", query));
        assert!(answer.contains(r#""result":{}"#), "{answer}");
    }
    stop.send(()).unwrap();
    let mut notices = [client.receive(), client.receive()];
    notices.sort();
    // As `subscribe` in bft/rpc/core/events.go words it.
    let notice = |id| {
        format!(
            r#"{{"jsonrpc":"2.0","id":"{id}","error":{{"code":-32000,"message":"Server error","data":"subscription was canceled (reason: CometBFT exited)"}}}}"#
        )
    };
    assert_eq!(notices, [notice("a"), notice("b")]);
    assert!(client.0.read().is_err());
    assert!(quiet.0.read().is_err());
    // Well before `client_time`.
    let ended =
        async { tokio::time::timeout(Duration::from_secs(5), serving).await };
    runtime.block_on(ended).unwrap().unwrap();
}
