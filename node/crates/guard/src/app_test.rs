//! The cases of the Go proxy's own tests, on the Rust proxy. With the path of
//! the Go binary in `COSMOGUARD_GO` they run on that one too.

use std::collections::BTreeMap;
use std::future::Future;
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicU16, AtomicUsize, Ordering::SeqCst};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use axum::body::Body;
use axum::extract::ws::{Message as Frame, WebSocketUpgrade};
use axum::extract::{FromRequestParts, Request};
use axum::response::Response;
use bytes::Bytes;
use futures_util::{SinkExt, StreamExt};
use http_body_util::{BodyExt, Full};
use hyper::HeaderMap;
use hyper_util::rt::{TokioExecutor, TokioIo};
use serde_json::{json, Value};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio_tungstenite::tungstenite;

use super::*;

#[derive(Clone, Debug)]
struct Seen {
    method: String,
    uri: String,
    headers: HeaderMap,
    body: Bytes,
}

type Handler = Arc<dyn Fn(&Seen) -> Response + Send + Sync>;

/// A node that answers what the test wants, and remembers the questions.
#[derive(Clone)]
struct Node {
    port: u16,
    grpc: u16,
    seen: Arc<Mutex<Vec<Seen>>>,
    /// Messages of the WebSocket connections.
    messages: Arc<Mutex<Vec<Value>>>,
    events: tokio::sync::broadcast::Sender<Value>,
    sockets: Arc<AtomicUsize>,
}

impl Node {
    async fn start(handler: Handler) -> Self {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let grpc = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let node = Self {
            port: listener.local_addr().unwrap().port(),
            grpc: grpc.local_addr().unwrap().port(),
            seen: Arc::default(),
            messages: Arc::default(),
            events: tokio::sync::broadcast::channel(100).0,
            sockets: Arc::default(),
        };
        let http = node.clone();
        let app = Router::new().fallback(move |request: Request| {
            let (node, handler) = (http.clone(), handler.clone());
            async move { node.answer(request, handler).await }
        });
        tokio::spawn(async move { axum::serve(listener, app).await });
        tokio::spawn(node.clone().grpc(grpc));
        node
    }

    async fn answer(self, request: Request, handler: Handler) -> Response {
        let (mut head, body) = request.into_parts();
        if head.headers.contains_key("upgrade") {
            let upgrade = WebSocketUpgrade::from_request_parts(&mut head, &());
            return upgrade.await.unwrap().on_upgrade(|s| self.socket(s));
        }
        let Ok(body) = body.collect().await else {
            return Response::new(Body::empty());
        };
        let seen = Seen {
            method: head.method.to_string(),
            uri: head.uri.to_string(),
            headers: head.headers,
            body: body.to_bytes(),
        };
        self.seen.lock().unwrap().push(seen.clone());
        handler(&seen)
    }

    async fn socket(self, mut socket: axum::extract::ws::WebSocket) {
        let mut events = self.events.subscribe();
        self.sockets.fetch_add(1, SeqCst);
        let mut subscribed: Vec<Value> = Vec::new();
        loop {
            let text = tokio::select! {
                event = events.recv() => {
                    for id in &subscribed {
                        let event = match id {
                            Value::String(id) if id.starts_with("0x") => json!({
                                "jsonrpc": "2.0",
                                "method": "eth_subscription",
                                "params": {"subscription": id,
                                    "result": event.clone().unwrap()},
                            }),
                            id => json!({"jsonrpc": "2.0", "id": id,
                                "result": event.clone().unwrap()}),
                        };
                        let frame = Frame::Text(event.to_string().into());
                        socket.send(frame).await.unwrap();
                    }
                    continue;
                }
                frame = socket.recv() => match frame {
                    Some(Ok(Frame::Text(text))) => text,
                    Some(Ok(_)) => continue,
                    _ => return,
                },
            };
            let call: Value = serde_json::from_str(&text).unwrap();
            self.messages.lock().unwrap().push(call.clone());
            let id = call["id"].clone();
            let method = call["method"].as_str().unwrap();
            // The WebSocket server of the node reads the ID as a number. The
            // Go proxy sends text, so its messages pass here.
            let go = |id: &Value| {
                id.as_str().is_some_and(|i| i.starts_with("cosmoguard-"))
            };
            if method.starts_with("eth_") {
                assert!(id.is_number() || go(&id), "{call}");
            }
            let result = match method {
                "subscribe" => {
                    subscribed.push(id.clone());
                    json!({})
                }
                "eth_subscribe" => {
                    let id = format!("0x{:x}", subscribed.len() + 10);
                    subscribed.push(json!(id));
                    json!(id)
                }
                "unsubscribe" | "unsubscribe_all" => {
                    subscribed.clear();
                    json!({})
                }
                "eth_unsubscribe" => {
                    subscribed.retain(|s| *s != call["params"][0]);
                    json!(true)
                }
                method => json!({"method": method, "params": call["params"]}),
            };
            let answer = json!({"jsonrpc": "2.0", "id": id, "result": result});
            let frame = Frame::Text(answer.to_string().into());
            if socket.send(frame).await.is_err() {
                return;
            }
        }
    }

    /// Answers each call with its own body.
    async fn grpc(self, listener: TcpListener) {
        loop {
            let (stream, _) = listener.accept().await.unwrap();
            let node = self.clone();
            let service = hyper::service::service_fn(
                move |request: Request<hyper::body::Incoming>| {
                    let node = node.clone();
                    async move {
                        let (head, body) = request.into_parts();
                        let body = body.collect().await?.to_bytes();
                        node.seen.lock().unwrap().push(Seen {
                            method: "GRPC".into(),
                            uri: head.uri.path().into(),
                            headers: head.headers,
                            body: body.clone(),
                        });
                        let mut trailers = HeaderMap::new();
                        let code = match head.uri.path() {
                            "/test.Query/Fail" => "5",
                            _ => "0",
                        };
                        trailers.insert("grpc-status", code.parse().unwrap());
                        trailers.insert("x-tail", "t".parse().unwrap());
                        let body = Full::new(body)
                            .with_trailers(async { Some(Ok(trailers)) });
                        let answer = Response::builder()
                            .header("content-type", "application/grpc")
                            .header("x-head", "h");
                        Ok::<_, hyper::Error>(answer.body(body).unwrap())
                    }
                },
            );
            tokio::spawn(
                hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), service),
            );
        }
    }

    fn count(&self, method: &str, path: &str) -> usize {
        let seen = self.seen.lock().unwrap();
        let matches = |s: &&Seen| {
            s.method == method && s.uri.split('?').next() == Some(path)
        };
        seen.iter().filter(matches).count()
    }

    fn last(&self) -> Seen {
        self.seen.lock().unwrap().last().unwrap().clone()
    }

    fn sent(&self, method: &str) -> Vec<Value> {
        let messages = self.messages.lock().unwrap();
        let calls = messages.iter().filter(|m| m["method"] == method);
        calls.cloned().collect()
    }
}

#[derive(Debug)]
struct Answer {
    status: u16,
    headers: HeaderMap,
    body: String,
}

impl Answer {
    fn header(&self, name: &str) -> &str {
        self.headers.get(name).map_or("", |v| v.to_str().unwrap())
    }

    fn json(&self) -> Value {
        serde_json::from_str(&self.body).unwrap_or_else(|e| {
            panic!("{e}: {:?}", self.body);
        })
    }
}

/// A running proxy, of either kind.
struct Proxy {
    go: bool,
    first_port: u16,
    file: PathBuf,
    client: crate::upstream::HttpClient,
    child: Option<Child>,
    signal: Arc<tokio::sync::Notify>,
    ended: Arc<AtomicBool>,
}

impl Drop for Proxy {
    fn drop(&mut self) {
        if let Some(child) = &mut self.child {
            let _ = child.kill();
            let _ = child.wait();
        }
        let _ = std::fs::remove_dir_all(self.file.parent().unwrap());
    }
}

#[derive(Clone, Copy)]
enum Port {
    Rpc,
    Lcd,
    Grpc,
    Evm,
    EvmWs,
    Metrics,
}

/// Ports below those that the system gives to others.
fn free_ports(count: u16) -> u16 {
    static NEXT: AtomicU16 = AtomicU16::new(0);
    let base = 12_000 + (std::process::id() % 1000) as u16 * 16;
    loop {
        let first = base + NEXT.fetch_add(count, SeqCst) % 4000;
        let free = |p| std::net::TcpListener::bind(("127.0.0.1", p)).is_ok();
        if (first..first + count).all(free) {
            return first;
        }
    }
}

impl Proxy {
    async fn start(go: Option<&str>, config: &str, nodes: &[Node]) -> Self {
        static COUNT: AtomicUsize = AtomicUsize::new(0);
        let count = COUNT.fetch_add(1, SeqCst);
        let folder = std::env::temp_dir()
            .join(format!("cosmoguard-{}-{count}", std::process::id()));
        std::fs::create_dir_all(&folder).unwrap();
        let first_port = free_ports(6);
        let proxy = Self {
            go: go.is_some(),
            first_port,
            file: folder.join("cosmoguard.yaml"),
            client: http_client(),
            child: None,
            signal: Arc::default(),
            ended: Arc::default(),
        };
        proxy.write(config, nodes);
        let mut proxy = proxy;
        match go {
            Some(program) => {
                let log = std::fs::File::create(folder.join("log")).unwrap();
                let child = Command::new(program)
                    .arg("-config")
                    .arg(&proxy.file)
                    // The same for both, whatever the machine has.
                    .env("GOMAXPROCS", "4")
                    .env("TOKIO_WORKER_THREADS", "4")
                    .stderr(log)
                    .stdout(Stdio::null())
                    .spawn();
                proxy.child = Some(child.unwrap());
            }
            None => {
                let config = Config::read(&proxy.file).unwrap();
                let app = App::new(config).unwrap();
                let (signal, ended) =
                    (proxy.signal.clone(), proxy.ended.clone());
                let signal = async move { signal.notified().await };
                let run = app.run(proxy.file.clone(), Config::read, signal);
                tokio::spawn(async move {
                    run.await.unwrap();
                    ended.store(true, SeqCst);
                });
            }
        }
        let start = Instant::now();
        loop {
            let answer = proxy.get(Port::Metrics, "/readyz").await;
            if answer.status == 200 {
                break;
            }
            let time = start.elapsed();
            let ended = match &mut proxy.child {
                Some(child) => child.try_wait().unwrap().is_some(),
                None => false,
            };
            if ended || time > Duration::from_secs(20) {
                let log = std::fs::read_to_string(folder.join("log"));
                let log = log.unwrap_or_default();
                let end: Vec<_> = log.lines().rev().take(5).collect();
                panic!("not ready: {answer:?} {end:#?}");
            }
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
        // `/readyz` says nothing about the WebSockets to the nodes.
        let expected = match config.contains("webSocketEnabled: true") {
            _ if config.contains("nodes:") => 0,
            true => 4,
            false => 2,
        };
        let open =
            || nodes.iter().map(|n| n.sockets.load(SeqCst)).sum::<usize>();
        while open() < expected {
            assert!(start.elapsed() < Duration::from_secs(20), "{}", open());
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
        proxy
    }

    fn stop(&self) {
        match &self.child {
            None => self.signal.notify_one(),
            Some(child) => {
                let id = child.id().to_string();
                let sent = Command::new("kill").args(["-TERM", &id]).status();
                assert!(sent.unwrap().success());
            }
        }
    }

    fn write(&self, config: &str, nodes: &[Node]) {
        let mut text = String::from("host: 127.0.0.1\nenableEvm: true\n");
        let names = [
            "rpcPort",
            "lcdPort",
            "grpcPort",
            "evmRpcPort",
            "evmRpcWsPort",
        ];
        for (name, port) in names.iter().zip(self.first_port..) {
            text += &format!("{name}: {port}\n");
        }
        if !config.contains("metrics:") {
            let port = self.first_port + 5;
            text += &format!("metrics: {{enable: true, port: {port}}}\n");
        }
        if !config.contains("nodes:") {
            text += "nodes:\n";
            for (i, node) in nodes.iter().enumerate() {
                let (http, grpc) = (node.port, node.grpc);
                text += &format!(
                    "- {{name: n{i}, host: 127.0.0.1, rpcPort: {http}, \
                     lcdPort: {http}, grpcPort: {grpc}, evmRpcPort: {http}, \
                     evmRpcWsPort: {http}{}}}\n",
                    config
                        .lines()
                        .find_map(|l| l.strip_prefix("#node: "))
                        .unwrap_or("")
                );
            }
        }
        let new = self.file.with_extension("new");
        let mut text = text + config;
        for (i, node) in nodes.iter().enumerate() {
            text = text.replace(&format!("PORT{i}"), &node.port.to_string());
        }
        std::fs::write(&new, text).unwrap();
        std::fs::rename(new, &self.file).unwrap();
    }

    fn address(&self, port: Port) -> String {
        format!("127.0.0.1:{}", self.first_port + port as u16)
    }

    async fn send(
        &self,
        port: Port,
        method: &str,
        path: &str,
        headers: &[(&str, &str)],
        body: impl Into<Bytes>,
    ) -> Answer {
        let uri = format!("http://{}{path}", self.address(port));
        let mut request = hyper::Request::builder()
            .method(method)
            .uri(uri)
            .header("host", "test.example");
        for (name, value) in headers {
            request = request.header(*name, *value);
        }
        let request = request.body(Full::new(body.into())).unwrap();
        let Ok(answer) = self.client.request(request).await else {
            return Answer {
                status: 0,
                headers: HeaderMap::new(),
                body: String::new(),
            };
        };
        let (head, body) = answer.into_parts();
        let body = body.collect().await.map(|b| b.to_bytes());
        Answer {
            status: head.status.as_u16(),
            headers: head.headers,
            body: String::from_utf8(body.unwrap_or_default().into()).unwrap(),
        }
    }

    async fn get(&self, port: Port, path: &str) -> Answer {
        self.send(port, "GET", path, &[], "").await
    }

    async fn post(&self, port: Port, body: impl ToString) -> Answer {
        let json = [("content-type", "application/json")];
        self.send(port, "POST", "/", &json, body.to_string()).await
    }

    async fn socket(&self, port: Port, path: &str) -> Socket {
        let url = format!("ws://{}{path}", self.address(port));
        Socket(tokio_tungstenite::connect_async(url).await.unwrap().0)
    }

    async fn grpc(&self, path: &str, body: &[u8]) -> (HeaderMap, Vec<u8>) {
        let stream = TcpStream::connect(self.address(Port::Grpc)).await;
        let (mut client, connection) =
            hyper::client::conn::http2::Builder::new(TokioExecutor::new())
                .handshake(TokioIo::new(stream.unwrap()))
                .await
                .unwrap();
        tokio::spawn(connection);
        let mut message = vec![0];
        message.extend((body.len() as u32).to_be_bytes());
        message.extend(body);
        let request = hyper::Request::post(format!("http://test{path}"))
            .header("content-type", "application/grpc")
            .header("te", "trailers")
            .body(Full::new(Bytes::from(message)))
            .unwrap();
        let (head, body) =
            client.send_request(request).await.unwrap().into_parts();
        let body = body.collect().await.unwrap();
        let mut headers = head.headers;
        headers.extend(body.trailers().cloned().unwrap_or_default());
        (headers, body.to_bytes().to_vec())
    }
}

struct Socket(
    tokio_tungstenite::WebSocketStream<
        tokio_tungstenite::MaybeTlsStream<TcpStream>,
    >,
);

impl Socket {
    async fn send(&mut self, message: impl ToString) {
        let text = tungstenite::Message::text(message.to_string());
        self.0.send(text).await.unwrap();
    }

    async fn next(&mut self) -> Value {
        let next = tokio::time::timeout(Duration::from_secs(10), self.0.next());
        match next.await.expect("no message").unwrap().unwrap() {
            tungstenite::Message::Text(text) => {
                serde_json::from_str(&text).unwrap()
            }
            other => panic!("{other:?}"),
        }
    }

    async fn call(&mut self, message: Value) -> Value {
        self.send(message).await;
        self.next().await
    }

    async fn quiet(&mut self) {
        let next =
            tokio::time::timeout(Duration::from_millis(300), self.0.next());
        assert!(next.await.is_err(), "unexpected message");
    }
}

fn json_answer(body: impl ToString) -> Response {
    Response::builder()
        .header("content-type", "application/json")
        .body(Body::from(body.to_string()))
        .unwrap()
}

/// A result for each call, with the method and the params.
fn echo(seen: &Seen) -> Response {
    let one = |call: &Value| {
        json!({"jsonrpc": "2.0", "id": call["id"],
            "result": {"method": call["method"], "params": call["params"]}})
    };
    match serde_json::from_slice(&seen.body) {
        Ok(Value::Array(calls)) => {
            json_answer(Value::Array(calls.iter().map(one).collect()))
        }
        Ok(call @ Value::Object(_)) => json_answer(one(&call)),
        _ => json_answer(json!({"uri": seen.uri})),
    }
}

const OPEN: &str = "
lcd: {default: allow}
rpc: {default: allow, webSocketEnabled: true, webSocketConnections: 2, \
jsonrpc: {default: allow}}
grpc: {default: allow}
evm: {rpc: {default: allow}, ws: {default: allow, webSocketConnections: 2}}
";

fn with(part: &str, new: &str) -> String {
    let lines = OPEN.lines().map(|l| match l.starts_with(part) {
        true => new,
        false => l,
    });
    lines.collect::<Vec<_>>().join("\n") + "\n"
}

/// Runs a case on each proxy, with nodes of its own.
async fn each<F: Future<Output = ()>>(
    config: &str,
    handlers: Vec<Handler>,
    case: impl Fn(Arc<Proxy>, Vec<Node>) -> F,
) {
    let go = std::env::var("COSMOGUARD_GO").ok();
    for program in [None].into_iter().chain(go.as_deref().map(Some)) {
        let mut nodes = Vec::new();
        for handler in &handlers {
            nodes.push(Node::start(handler.clone()).await);
        }
        let proxy = Arc::new(Proxy::start(program, config, &nodes).await);
        println!("go: {}", proxy.go);
        nodes.iter().for_each(|n| n.seen.lock().unwrap().clear());
        case(proxy, nodes).await;
    }
}

macro_rules! case {
    ($name:ident, $config:expr, $handlers:expr, |$proxy:ident, $nodes:ident| $body:block) => {
        #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
        async fn $name() {
            let handlers: Vec<Handler> = $handlers;
            each(&$config, handlers, |$proxy, $nodes| async move { $body })
                .await;
        }
    };
}

/// Compares what the Go proxy did with what the Rust proxy did.
fn same<T: PartialEq + std::fmt::Debug>(results: &[Vec<T>]) {
    let others = results.iter().skip(1);
    let pairs = others.flat_map(|go| results[0].iter().zip(go));
    let different: Vec<_> = pairs.filter(|(rust, go)| rust != go).collect();
    for (rust, go) in &different {
        println!("Rust: {rust:?}\nGo:   {go:?}\n");
    }
    assert!(different.is_empty());
}

fn one(handler: fn(&Seen) -> Response) -> Vec<Handler> {
    vec![Arc::new(handler)]
}

case!(passes_requests_on, OPEN, one(echo), |proxy, nodes| {
    let answer = proxy
        .get(Port::Lcd, "/cosmos/bank/v1beta1/params?a=%2f")
        .await;
    assert_eq!(answer.status, 200);
    assert_eq!(answer.header("content-type"), "application/json");
    assert_eq!(nodes[0].count("GET", "/cosmos/bank/v1beta1/params"), 1);

    let hello = r#"{"hello":"world"}"#;
    let headers = [("content-type", "application/json")];
    proxy
        .send(Port::Lcd, "POST", "/echo?foo=bar", &headers, hello)
        .await;
    let seen = nodes[0].last();
    assert_eq!((&*seen.method, &*seen.uri), ("POST", "/echo?foo=bar"));
    assert_eq!(seen.body, hello);

    let answer = proxy.get(Port::Evm, "/x").await;
    assert_eq!(answer.status, 200);
    // The port for WebSocket clients has nothing else.
    assert_eq!(proxy.get(Port::EvmWs, "/x").await.status, 401);
});

case!(
    rules_allow_and_deny,
    with(
        "lcd",
        "lcd: {default: deny, rules: [{priority: 100, action: allow, \
        paths: [/cosmos/**], methods: [GET]}]}"
    ),
    one(echo),
    |proxy, nodes| {
        assert_eq!(proxy.get(Port::Lcd, "/cosmos/x/params").await.status, 200);
        let denied = proxy.get(Port::Lcd, "/secret").await;
        assert_eq!(denied.status, 401);
        assert_eq!(denied.body, "unauthorized");
        let post = proxy.send(Port::Lcd, "POST", "/cosmos/x", &[], "").await;
        assert_eq!(post.status, 401);
        assert_eq!(nodes[0].seen.lock().unwrap().len(), 1);
    }
);

const CACHED: &str = "lcd: {default: allow, rules: [\
    {priority: 100, action: allow, paths: [/block], methods: [GET], \
    query: {height: '*'}, cache: {enable: true, ttl: 1h}}, \
    {priority: 200, action: allow, paths: [/block], methods: [GET]}, \
    {priority: 300, action: allow, paths: [/text], methods: [GET], cache: \
    {enable: true, ttl: 1h, preserveHeaders: [X-Custom-Header]}}]}";

case!(
    caches_answers,
    with("lcd", CACHED),
    one(|_| {
        Response::builder()
            .header("content-type", "text/plain; charset=utf-8")
            .header("content-encoding", "identity")
            .header("cache-control", "max-age=60")
            .header("x-custom-header", "kept")
            .header("x-internal-secret", "dropped")
            .body(Body::from("payload"))
            .unwrap()
    }),
    |proxy, nodes| {
        for height in ["12", "12"] {
            let path = format!("/block?height={height}");
            assert_eq!(proxy.get(Port::Lcd, &path).await.body, "payload");
        }
        proxy.get(Port::Lcd, "/block").await;
        proxy.get(Port::Lcd, "/block").await;
        assert_eq!(nodes[0].count("GET", "/block"), 3);

        let first = proxy.get(Port::Lcd, "/text").await;
        assert_eq!(first.header("x-cosmoguard-cache"), "miss");
        let hit = proxy.get(Port::Lcd, "/text").await;
        assert_eq!(hit.header("x-cosmoguard-cache"), "hit");
        let kind = "text/plain; charset=utf-8";
        assert_eq!(hit.header("content-type"), kind);
        assert_eq!(hit.header("content-encoding"), "identity");
        assert_eq!(hit.header("cache-control"), "max-age=60");
        assert_eq!(hit.header("x-custom-header"), "kept");
        assert_eq!(hit.header("x-internal-secret"), "");
        assert_eq!(hit.body, "payload");
        assert_eq!(nodes[0].count("GET", "/text"), 1);
    }
);

case!(
    one_fetch_for_many,
    with("lcd", CACHED),
    one(|_| {
        std::thread::sleep(Duration::from_millis(200));
        json_answer("1")
    }),
    |proxy, nodes| {
        let calls = (0..20).map(|_| proxy.get(Port::Lcd, "/text"));
        for answer in futures_util::future::join_all(calls).await {
            assert_eq!((answer.status, &*answer.body), (200, "1"));
        }
        assert_eq!(nodes[0].count("GET", "/text"), 1);
    }
);

case!(
    json_rpc,
    with(
        "rpc",
        "rpc: {default: allow, webSocketEnabled: true, rules: \
        [{paths: [/], methods: [POST], action: allow}], jsonrpc: {default: \
        allow, maxBatchSize: 3, rules: [{methods: [secret], action: deny}, \
        {methods: [cached], action: allow, cache: {enable: true, ttl: 1h}}]}}"
    ),
    one(echo),
    |proxy, nodes| {
        let call = |id: Value, method: &str| json!({"jsonrpc": "2.0", "id": id, "method": method, "params": []});
        let answer = proxy.post(Port::Rpc, call(json!(7), "status")).await;
        assert_eq!(answer.status, 200);
        assert_eq!(
            answer.json(),
            json!({"jsonrpc": "2.0", "id": 7,
                "result": {"method": "status", "params": []}})
        );
        let answer = proxy.post(Port::Rpc, call(json!(1), "secret")).await;
        assert!(answer.json()["error"]["code"].is_i64(), "{answer:?}");
        assert!(answer.json()["result"].is_null());
        assert_eq!(nodes[0].count("POST", "/"), 1);

        let null = proxy.post(Port::Rpc, call(Value::Null, "notify")).await;
        assert_eq!(null.status, 200);
        assert_eq!(nodes[0].count("POST", "/"), 2);

        for id in [json!(1), json!("two")] {
            let answer = proxy.post(Port::Rpc, call(id.clone(), "cached")).await;
            assert_eq!(answer.json()["id"], id);
            assert_eq!(answer.json()["result"]["method"], "cached");
        }
        assert_eq!(nodes[0].count("POST", "/"), 3);

        let batch: Value = json!([
            call(json!(1), "status"),
            call(json!(2), "secret"),
            call(json!(3), "cached"),
        ]);
        let answer = proxy.post(Port::Rpc, &batch).await;
        assert_eq!(answer.status, 200);
        let answers = answer.json();
        let by_id: BTreeMap<i64, &Value> = answers
            .as_array()
            .unwrap()
            .iter()
            .map(|a| (a["id"].as_i64().unwrap(), a))
            .collect();
        assert_eq!(by_id.len(), 3);
        assert_eq!(by_id[&1]["result"]["method"], "status");
        assert!(by_id[&2]["error"]["code"].is_i64());
        assert_eq!(by_id[&3]["result"]["method"], "cached");

        let many = Value::Array(vec![call(json!(1), "status"); 4]);
        assert_eq!(proxy.post(Port::Rpc, many).await.status, 413);
        let empty = proxy.post(Port::Rpc, "[]").await;
        assert_eq!(empty.status, 200);
        assert_eq!(empty.json()["error"]["code"], -32600);
        assert_eq!(empty.json()["error"]["message"], "Invalid Request");
    }
);

/// Texts that are not quite JSON-RPC, with the answers of the Go proxy.
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn odd_calls_get_the_same_answers() {
    let odd = [
        "",
        "{",
        "null",
        "1",
        "[1]",
        "[[]]",
        "{}",
        "[{}]",
        r#"{"jsonrpc":"1.0","id":1,"method":"a"}"#,
        r#"{"id":1,"method":"a"}"#,
        r#"{"jsonrpc":"2.0","id":1}"#,
        r#"{"jsonrpc":"2.0","id":1.5,"method":"a"}"#,
        r#"{"jsonrpc":"2.0","id":{},"method":"a"}"#,
        r#"{"jsonrpc":"2.0","id":1,"method":""}"#,
        r#"{"jsonrpc":"2.0","id":1,"method":"a","params":3}"#,
        r#"{"jsonrpc":"2.0","method":"a"}"#,
        r#"{"jsonrpc":"2.0","id":1,"method":"a"} x"#,
        r#"[{"jsonrpc":"2.0","method":"a"}]"#,
        r#"{"jsonrpc":"2.0","id":"<>","method":"secret"}"#,
    ];
    let config = with(
        "rpc",
        "rpc: {default: allow, jsonrpc: {default: allow, \
        rules: [{methods: [secret], action: deny}]}}",
    );
    let results = Arc::new(Mutex::new(Vec::new()));
    each(&config, one(echo), |proxy, nodes| {
        let results = results.clone();
        async move {
            let mut all = Vec::new();
            for text in odd {
                let before = nodes[0].seen.lock().unwrap().len();
                let answer = proxy.post(Port::Rpc, text).await;
                let after = nodes[0].seen.lock().unwrap().len();
                all.push((text, answer.status, answer.body, after - before));
            }
            results.lock().unwrap().push(all);
        }
    })
    .await;
    same(&results.lock().unwrap());
}

const LIMITED: &str = "lcd: {default: allow, rules: [\
    {priority: 100, action: allow, paths: [/ip], methods: [GET], \
    rateLimit: {rate: 2/m, burst: 2, scope: per-ip}}, \
    {priority: 100, action: allow, paths: [/all], methods: [GET], \
    rateLimit: {rate: 1/m, burst: 1, scope: global}}]}";

case!(
    rate_limits,
    with("lcd", LIMITED),
    one(echo),
    |proxy, nodes| {
        for status in [200, 200, 429] {
            let answer = proxy.get(Port::Lcd, "/ip").await;
            assert_eq!(answer.status, status);
            if status == 429 {
                let wait: u64 = answer.header("retry-after").parse().unwrap();
                assert!((1..=60).contains(&wait), "{wait}");
            }
        }
        assert_eq!(nodes[0].count("GET", "/ip"), 2);
        for (ip, status) in [("1.2.3.4", 200), ("5.6.7.8", 429)] {
            let from = [("x-real-ip", ip)];
            let answer = proxy.send(Port::Lcd, "GET", "/all", &from, "").await;
            assert_eq!(answer.status, status);
        }
        assert_eq!(proxy.get(Port::Lcd, "/free").await.status, 200);
    }
);

const CORS: &str = "
cors: {enable: true, allowedOrigins: ['https://app.example.com'], \
allowedMethods: [GET, POST, OPTIONS], \
allowedHeaders: [Authorization, Content-Type], maxAge: 600s}
";

case!(
    cors,
    OPEN.to_string() + CORS,
    one(|_| {
        let mut answer = json_answer("{}");
        let any = HeaderValue::from_static("*");
        answer
            .headers_mut()
            .insert("access-control-allow-origin", any);
        answer
    }),
    |proxy, nodes| {
        let ask = |origin| {
            [
                ("origin", origin),
                ("access-control-request-method", "GET"),
                ("access-control-request-headers", "Authorization"),
            ]
        };
        let (good, evil) = ("https://app.example.com", "https://evil.com");
        let allow = "access-control-allow-origin";
        let answer =
            proxy.send(Port::Lcd, "OPTIONS", "/x", &ask(good), "").await;
        assert_eq!(answer.status, 204);
        assert_eq!(answer.header(allow), good);
        let get = |name| answer.header(name);
        assert_eq!(get("access-control-allow-methods"), "GET, POST, OPTIONS");
        let headers = "Authorization, Content-Type";
        assert_eq!(get("access-control-allow-headers"), headers);
        assert_eq!(get("access-control-max-age"), "600");
        let answer =
            proxy.send(Port::Lcd, "OPTIONS", "/x", &ask(evil), "").await;
        assert_eq!((answer.status, answer.header(allow)), (403, ""));
        assert_eq!(nodes[0].seen.lock().unwrap().len(), 0);

        for (origin, allowed) in [(good, good), (evil, "")] {
            let from = [("origin", origin)];
            let answer = proxy.send(Port::Lcd, "GET", "/x", &from, "").await;
            assert_eq!((answer.status, answer.header(allow)), (200, allowed));
        }
    }
);

case!(
    escapes_what_the_client_did_not,
    OPEN,
    one(echo),
    |proxy, nodes| {
        if proxy.go {
            // It sends the quotes as they are, and this node refuses them.
            return;
        }
        let address = proxy.address(Port::Lcd);
        let mut stream = TcpStream::connect(address).await.unwrap();
        let request = "GET /tx_search?query=\"tx.height>5\" HTTP/1.1\r\n\
                   Host: a\r\nConnection: close\r\n\r\n";
        // In pieces, as a network may deliver it.
        for piece in request.as_bytes().chunks(7) {
            stream.write_all(piece).await.unwrap();
            tokio::time::sleep(Duration::from_millis(1)).await;
        }
        let mut answer = String::new();
        stream.read_to_string(&mut answer).await.unwrap();
        assert!(answer.starts_with("HTTP/1.1 200"), "{answer}");
        let expected = "/tx_search?query=%22tx.height%3E5%22";
        assert_eq!(nodes[0].last().uri, expected);
    }
);

case!(request_ids, OPEN, one(echo), |proxy, nodes| {
    let answer = proxy.get(Port::Lcd, "/x").await;
    let id = answer.header("x-request-id");
    assert_eq!(id.len(), 16, "{id}");
    assert!(id.bytes().all(|b| b.is_ascii_hexdigit()));
    assert_eq!(nodes[0].last().headers["x-request-id"], id);
    let own = [("x-request-id", "operator-supplied-trace-id-001")];
    let answer = proxy.send(Port::Lcd, "GET", "/x", &own, "").await;
    assert_eq!(answer.header("x-request-id"), own[0].1);
    assert_eq!(nodes[0].last().headers["x-request-id"], own[0].1);
});

const SERVER: &str = "
server: {readHeaderTimeout: 200ms, readTimeout: 5s, writeTimeout: 5s, \
idleTimeout: 5s, maxRequestBody: 1024}
";

case!(
    limits_requests,
    OPEN.to_string() + SERVER,
    one(echo),
    |proxy, nodes| {
        let send =
            |size| proxy.send(Port::Lcd, "POST", "/echo", &[], "x".repeat(size));
        assert_eq!(send(2048).await.status, 413);
        assert_eq!(nodes[0].count("POST", "/echo"), 0);
        assert_eq!(send(1024).await.status, 200);
        assert_eq!(nodes[0].count("POST", "/echo"), 1);

        let address = proxy.address(Port::Lcd);
        let mut slow = TcpStream::connect(&address).await.unwrap();
        let start = Instant::now();
        slow.write_all(b"GET / HTTP/1.1\r\nHost: x\r\n")
            .await
            .unwrap();
        let mut rest = Vec::new();
        let _ = slow.read_to_end(&mut rest).await;
        let time = start.elapsed();
        let expected = Duration::from_millis(150)..Duration::from_millis(1500);
        assert!(expected.contains(&time), "{time:?}");

        let mut chunked = TcpStream::connect(&address).await.unwrap();
        let head = "POST /chunked HTTP/1.1\r\nHost: x\r\n\
            Transfer-Encoding: chunked\r\nConnection: close\r\n\r\n800\r\n";
        let body = head.to_string() + &"x".repeat(2048) + "\r\n0\r\n\r\n";
        chunked.write_all(body.as_bytes()).await.unwrap();
        let _ = chunked.read_to_end(&mut rest).await;
        let seen = nodes[0].seen.lock().unwrap();
        let largest = seen.iter().map(|s| s.body.len()).max();
        assert!(largest <= Some(1024), "{largest:?}");
    }
);

fn count_by(answer: fn() -> Response) -> Handler {
    Arc::new(move |_| answer())
}

fn sick() -> Response {
    let mut answer = Response::new(Body::empty());
    *answer.status_mut() = StatusCode::SERVICE_UNAVAILABLE;
    answer
}

fn healthy() -> Response {
    Response::new(Body::from("ok"))
}

case!(
    shares_the_load,
    OPEN,
    vec![count_by(healthy), count_by(healthy)],
    |proxy, nodes| {
        for _ in 0..6 {
            assert_eq!(proxy.get(Port::Lcd, "/x").await.status, 200);
        }
        assert_eq!(nodes[0].count("GET", "/x"), 3);
        assert_eq!(nodes[1].count("GET", "/x"), 3);
    }
);

const BREAKER: &str = "
#node: , circuitBreaker: {enable: true, consecutiveFailures: 3, \
cooldownPeriod: 30s}
";

case!(
    leaves_a_failing_node,
    OPEN.to_string() + BREAKER,
    vec![count_by(sick), count_by(healthy)],
    |proxy, nodes| {
        for _ in 0..30 {
            proxy.get(Port::Lcd, "/x").await;
        }
        let sick = nodes[0].count("GET", "/x");
        assert!((1..=5).contains(&sick), "{sick}");
        assert!(nodes[1].count("GET", "/x") >= 25);
    }
);

const CHECKED: &str = "
#node: , healthcheck: {path: /health, service: lcd, interval: 50ms, \
timeout: 1s, unhealthyAfter: 2, healthyAfter: 1}
";

case!(
    checks_the_nodes,
    OPEN.to_string() + CHECKED,
    vec![count_by(sick), count_by(healthy)],
    |proxy, nodes| {
        tokio::time::sleep(Duration::from_millis(500)).await;
        for _ in 0..10 {
            assert_eq!(proxy.get(Port::Lcd, "/x").await.status, 200);
        }
        assert_eq!(nodes[0].count("GET", "/x"), 0);
        assert_eq!(nodes[1].count("GET", "/x"), 10);
        let info = proxy.get(Port::Metrics, "/info").await.json();
        assert_eq!(info["upstreams"], json!({"count": 2, "healthy": 1}));
    }
);

case!(metrics_port, OPEN, one(echo), |proxy, _nodes| {
    let get = |path| proxy.get(Port::Metrics, path);
    assert_eq!(get("/healthz").await.body, "ok");
    assert_eq!(get("/readyz").await.body, "ready");
    let info = get("/info").await;
    assert_eq!(info.header("content-type"), "application/json");
    for key in ["uptime_seconds", "upstreams", "started_at", "version"] {
        assert!(!info.json()[key].is_null(), "{key}");
    }
    let post = proxy.send(Port::Metrics, "POST", "/readyz", &[], "").await;
    assert_eq!((post.status, post.header("allow")), (405, "GET, HEAD"));
    assert_eq!(get("/other").await.status, 404);

    proxy.get(Port::Lcd, "/x").await;
    proxy
        .post(Port::Rpc, r#"{"jsonrpc":"2.0","id":1,"method":"a"}"#)
        .await;
    let metrics = get("/metrics").await;
    assert_eq!(metrics.status, 200);
    let has = |all: &[&str]| {
        let line = |l: &str| all.iter().all(|part| l.contains(part));
        assert!(metrics.body.lines().any(line), "{all:?}\n{}", metrics.body);
    };
    has(&[
        "cosmoguard_upstream_requests_total{",
        "pool=\"lcd\"",
        "rule_id=\"default\"",
        "upstream=\"n0\"",
        "} 1",
    ]);
    has(&[
        "cosmoguard_upstream_healthy{",
        "pool=\"rpc\"",
        "upstream=\"n0\"",
        "} 1",
    ]);
});

case!(
    web_socket_calls,
    with(
        "rpc",
        "rpc: {default: allow, webSocketEnabled: true, \
        webSocketConnections: 2, jsonrpc: {default: allow, rules: [\
        {methods: [secret], action: deny}, {methods: [cached], action: allow, \
        cache: {enable: true, ttl: 1h}}]}}"
    ),
    one(echo),
    |proxy, nodes| {
        let mut socket = proxy.socket(Port::Rpc, "/websocket").await;
        let call = |id: Value, method: &str| json!({"jsonrpc": "2.0", "id": id, "method": method, "params": {}});
        let answer = socket.call(call(json!("a"), "status")).await;
        assert_eq!(answer["id"], "a");
        assert_eq!(answer["result"]["method"], "status");
        let denied = socket.call(call(json!(2), "secret")).await;
        assert_eq!(denied["error"]["code"], 401, "{denied}");
        for id in [3, 4] {
            let answer = socket.call(call(json!(id), "cached")).await;
            assert_eq!(answer["id"], id);
        }
        assert_eq!(nodes[0].sent("cached").len(), 1);
        socket.send("{").await;
        assert_eq!(socket.next().await["error"]["code"], -32700);
        socket.send("[]").await;
        assert_eq!(socket.next().await["error"]["code"], -32600);
        assert_eq!(nodes[0].sent("secret").len(), 0);
    }
);

case!(comet_subscriptions, OPEN, one(echo), |proxy, nodes| {
    let node = &nodes[0];
    let subscribe = |id: i64, query: &str| {
        json!({"jsonrpc": "2.0", "id": id, "method": "subscribe",
            "params": {"query": query}})
    };
    let mut first = proxy.socket(Port::Rpc, "/websocket").await;
    let mut second = proxy.socket(Port::Rpc, "/websocket").await;
    let block = "tm.event='NewBlock'";
    let answer = first.call(subscribe(1, block)).await;
    assert_eq!(answer, json!({"jsonrpc": "2.0", "id": 1, "result": {}}));
    let answer = second.call(subscribe(2, block)).await;
    assert_eq!(answer["id"], 2);
    // One subscription at the node serves both.
    assert_eq!(node.sent("subscribe").len(), 1);
    let event = |n| json!({"query": block, "data": {"n": n}});
    node.events.send(event(1)).unwrap();
    for (socket, id) in [(&mut first, 1), (&mut second, 2)] {
        let got = socket.next().await;
        assert_eq!(got["id"], id);
        assert_eq!(got["result"], event(1));
    }
    let stop = json!({"jsonrpc": "2.0", "id": 9, "method": "unsubscribe",
        "params": {"query": block}});
    assert_eq!(first.call(stop).await["id"], 9);
    node.events.send(event(2)).unwrap();
    assert_eq!(second.next().await["result"], event(2));
    first.quiet().await;
    assert_eq!(node.sent("unsubscribe").len(), 0);
    drop(second);
    let start = Instant::now();
    while node.sent("unsubscribe").len() + node.sent("unsubscribe_all").len()
        == 0
    {
        assert!(start.elapsed() < Duration::from_secs(10));
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
});

case!(eth_subscriptions, OPEN, one(echo), |proxy, nodes| {
    let node = &nodes[0];
    let call = |id: i64, method: &str, params: Value| json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params});
    let mut socket = proxy.socket(Port::EvmWs, "/").await;
    let answer = socket
        .call(call(1, "eth_subscribe", json!(["newHeads"])))
        .await;
    let id = answer["result"].clone();
    assert!(id.is_string(), "{answer}");
    node.events.send(json!({"number": "0x1"})).unwrap();
    let event = socket.next().await;
    assert_eq!(event["method"], "eth_subscription");
    assert_eq!(event["params"]["subscription"], id);
    assert_eq!(event["params"]["result"], json!({"number": "0x1"}));
    let answer = socket.call(call(2, "eth_unsubscribe", json!([id]))).await;
    assert_eq!(answer["result"], true);
    node.events.send(json!({"number": "0x2"})).unwrap();
    socket.quiet().await;
    let answer = socket.call(call(3, "eth_chainId", json!([]))).await;
    assert_eq!(answer["result"]["method"], "eth_chainId");
});

// The params that the node gets, and which of them are one subscription.
case!(subscribe_params, OPEN, one(echo), |proxy, nodes| {
    let text = include_str!(
        "../../../../lib/cosmoguard/pkg/cosmoguard/testdata/\
         nibiru_subscribe_params.json"
    );
    let fixture: Value = serde_json::from_str(text).unwrap();
    let node = &nodes[0];
    let call = |method: &str, params: &Value| json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": params});
    for params in fixture["cases"].as_array().unwrap() {
        let mut socket = proxy.socket(Port::Rpc, "/websocket").await;
        let before = node.sent("subscribe").len();
        let answer = socket.call(call("subscribe", params)).await;
        assert_eq!(answer["result"], json!({}), "{params}");
        let sent = node.sent("subscribe");
        assert_eq!(sent.len(), before + 1, "{params}");
        // Only a query goes in the form that older nodes know, too.
        let query = params.get("query").filter(|_| params.get("slim").is_none());
        let expected = query.map_or(params.clone(), |q| json!([q]));
        assert_eq!(sent[before]["params"], expected);
    }
    for case in fixture["positional"].as_array().unwrap() {
        let mut socket = proxy.socket(Port::Rpc, "/websocket").await;
        let client = &case["client"];
        let answer = socket.call(call("subscribe", client)).await;
        assert_eq!(answer["result"], json!({}), "{client}");
    }
    for group in fixture["equivalent"].as_array().unwrap() {
        let mut sockets = Vec::new();
        for params in group.as_array().unwrap() {
            let mut socket = proxy.socket(Port::Rpc, "/websocket").await;
            let answer = socket.call(call("subscribe", params)).await;
            assert_eq!(answer["result"], json!({}), "{params}");
            sockets.push((socket, node.sent("subscribe").len()));
        }
        let counts: Vec<_> = sockets.iter().map(|s| s.1).collect();
        assert!(counts.iter().all(|c| *c == counts[0]), "{group} {counts:?}");
    }
});

case!(
    grpc,
    with(
        "grpc",
        "grpc: {default: allow, rules: [\
        {methods: [/test.Query/Secret], action: deny}, \
        {methods: [/test.Query/Limited], action: allow, rateLimit: \
        {rate: 1/m, burst: 1, scope: per-ip}}, \
        {methods: [/test.Query/Cached], action: allow, cache: \
        {enable: true, ttl: 1h}}]}"
    ),
    one(echo),
    |proxy, nodes| {
        let node = &nodes[0];
        let (headers, body) = proxy.grpc("/test.Query/Echo", b"hello").await;
        assert_eq!(body, b"\0\0\0\0\x05hello");
        assert_eq!(headers["grpc-status"], "0");
        assert_eq!(
            (&headers["x-head"], &headers["x-tail"]),
            (
                &HeaderValue::from_static("h"),
                &HeaderValue::from_static("t"),
            )
        );
        for (path, code, text) in [
            ("/test.Query/Secret", "7", "permission denied"),
            ("/test.Query/Fail", "5", ""),
            ("/test.Query/Limited", "0", ""),
            ("/test.Query/Limited", "8", "rate limit exceeded"),
        ] {
            let (headers, _) = proxy.grpc(path, b"x").await;
            assert_eq!(headers["grpc-status"], code, "{path}");
            let message = headers.get("grpc-message");
            assert_eq!(message.map_or("", |m| m.to_str().unwrap()), text);
        }
        for state in ["miss", "hit"] {
            let (headers, body) = proxy.grpc("/test.Query/Cached", b"a").await;
            assert_eq!(headers["x-cosmoguard-cache"], state);
            assert_eq!(headers["grpc-status"], "0");
            assert_eq!(headers["x-tail"], "t");
            assert_eq!(body, b"\0\0\0\0\x01a");
        }
        let (_, body) = proxy.grpc("/test.Query/Cached", b"b").await;
        assert_eq!(body, b"\0\0\0\0\x01b");
        assert_eq!(node.count("GRPC", "/test.Query/Cached"), 2);
        assert_eq!(node.count("GRPC", "/test.Query/Secret"), 0);
    }
);

case!(reloads_rules, OPEN, one(echo), |proxy, nodes| {
    assert_eq!(proxy.get(Port::Lcd, "/x").await.status, 200);
    let mut socket = proxy.socket(Port::Rpc, "/websocket").await;
    let subscribe = json!({"jsonrpc": "2.0", "id": 1, "method": "subscribe",
        "params": {"query": "tm.event='Tx'"}});
    assert_eq!(socket.call(subscribe).await["result"], json!({}));
    let closed = OPEN
        .replace("lcd: {default: allow}", "lcd: {default: deny}")
        .replace("jsonrpc: {default: allow}", "jsonrpc: {default: deny}");
    proxy.write(&closed, &nodes);
    let start = Instant::now();
    while proxy.get(Port::Lcd, "/x").await.status != 401 {
        assert!(start.elapsed() < Duration::from_secs(10), "no reload");
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    let text = proxy.get(Port::Metrics, "/metrics").await.body;
    let applied = "cosmoguard_config_reloads_total{outcome=\"applied\"} 1";
    assert!(text.contains(applied), "{text}");

    proxy.write("lcd: [", &nodes);
    let invalid = "cosmoguard_config_reloads_total{outcome=\"invalid\"} 1";
    let start = Instant::now();
    while !proxy
        .get(Port::Metrics, "/metrics")
        .await
        .body
        .contains(invalid)
    {
        assert!(start.elapsed() < Duration::from_secs(10), "no reload");
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    assert_eq!(proxy.get(Port::Lcd, "/x").await.status, 401);
});

const WS_LIMITS: &str = "
server: {wsAllowedOrigins: ['https://app.example.com'], \
websocketLimits: {maxConnectionsPerIP: 1}}
";

case!(
    limits_web_sockets,
    OPEN.to_string() + WS_LIMITS,
    one(echo),
    |proxy, _nodes| {
        let from = |origin| {
            [
                ("connection", "Upgrade"),
                ("upgrade", "websocket"),
                ("sec-websocket-version", "13"),
                ("sec-websocket-key", "dGhlIHNhbXBsZSBub25jZQ=="),
                ("origin", origin),
            ]
        };
        let evil = from("https://evil.com");
        let answer = proxy.send(Port::Rpc, "GET", "/websocket", &evil, "").await;
        assert_eq!(answer.status, 403);
        let answer = proxy.get(Port::Rpc, "/websocket").await;
        assert_eq!(answer.status, 400);

        let first = proxy.socket(Port::Rpc, "/websocket").await;
        let good = from("https://app.example.com");
        // Both ports count together.
        for (port, path) in [(Port::Rpc, "/websocket"), (Port::EvmWs, "/")] {
            let answer = proxy.send(port, "GET", path, &good, "").await;
            assert_eq!(answer.status, 429);
        }
        drop(first);
        let start = Instant::now();
        while proxy
            .send(Port::Rpc, "GET", "/websocket", &good, "")
            .await
            .status
            != 101
        {
            assert!(start.elapsed() < Duration::from_secs(5));
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    }
);

const WEIGHTED: &str = "
upstream: {strategy: weighted-round-robin}
nodes:
- {name: n0, host: 127.0.0.1, weight: 3, lcdPort: PORT0}
- {name: n1, host: 127.0.0.1, weight: 1, lcdPort: PORT1}
";

case!(
    weights_share_the_load,
    OPEN.to_string() + WEIGHTED,
    vec![count_by(healthy), count_by(healthy)],
    |proxy, nodes| {
        for _ in 0..8 {
            assert_eq!(proxy.get(Port::Lcd, "/x").await.status, 200);
        }
        assert_eq!(nodes[0].count("GET", "/x"), 6);
        assert_eq!(nodes[1].count("GET", "/x"), 2);
    }
);

case!(stops_in_order, OPEN, one(echo), |proxy, _nodes| {
    let mut socket = proxy.socket(Port::Rpc, "/websocket").await;
    let start = Instant::now();
    proxy.stop();
    // Load balancers see it first, and requests are still answered.
    while proxy.get(Port::Metrics, "/readyz").await.status != 503 {
        assert!(start.elapsed() < Duration::from_secs(3));
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    assert_eq!(proxy.get(Port::Lcd, "/x").await.status, 200);
    let end = tokio::time::timeout(Duration::from_secs(10), socket.0.next());
    match end.await.expect("the socket stays open") {
        Some(Ok(tungstenite::Message::Close(Some(frame)))) => {
            assert_eq!(u16::from(frame.code), 1001);
        }
        other => assert!(proxy.go, "{other:?}"),
    }
    drop(socket);
    while proxy.get(Port::Lcd, "/x").await.status != 0 {
        assert!(start.elapsed() < Duration::from_secs(12));
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    while !proxy.go && !proxy.ended.load(SeqCst) {
        assert!(start.elapsed() < Duration::from_secs(15), "still open");
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
});

#[test]
fn dates() {
    let text = |s| rfc3339(SystemTime::UNIX_EPOCH + Duration::from_secs(s));
    assert_eq!(text(0), "1970-01-01T00:00:00Z");
    assert_eq!(text(951_782_400), "2000-02-29T00:00:00Z");
    assert_eq!(text(1_798_761_599), "2026-12-31T23:59:59Z");
}

/// Raw requests must reach the node in the same way through both proxies.
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn odd_requests_reach_the_node_unchanged() {
    let requests = [
        "GET /status?dup=1&dup=2&empty= HTTP/1.1|Host: a.example",
        "GET /status?bad=%zz&semi=a;b&ok=%2f+%20&dup=1 HTTP/1.1|Host: a",
        "GET /a%2Fb?q=%2f+%20&x=1 HTTP/1.1|Host: a",
        "GET /a//b/../c/./d HTTP/1.1|Host: a",
        "GET /x HTTP/1.1|Host: a|Host: b",
        "GET http://b.example/x?y=1 HTTP/1.1|Host: a",
        "GET /x HTTP/1.0",
        "OPTIONS * HTTP/1.1|Host: a",
        "GET /x HTTP/1.0|Host: a",
        "HEAD /x HTTP/1.1|Host: a",
        "GET /x HTTP/1.1|Host: a|Te: gzip, trailers|Keep-Alive: 5|\
         Proxy-Authorization: x|Connection: close, X-Remove|X-Remove: 1",
        "GET /x HTTP/1.1|Host: a|X-Forwarded-For: 9.9.9.9|Via: 1.1 edge|\
         X-Forwarded-Host: b|X-Forwarded-Proto: https|X-Real-Ip: 9.9.9.9",
        "POST /x HTTP/1.1|Host: a|Content-Length: 5|X-Multi: 1|X-Multi: 2",
        "DELETE /x HTTP/1.1|Host: a",
        "GET /x HTTP/1.1",
        "GET /x HTTP/1.1|Host: a|Bad Header: 1",
        "GET x HTTP/1.1|Host: a",
    ];
    let results = Arc::new(Mutex::new(Vec::new()));
    each(OPEN, one(|_| json_answer("{}")), |proxy, nodes| {
        let results = results.clone();
        async move {
            let mut all = Vec::new();
            for request in requests {
                let mut text = request.replace('|', "\r\n");
                if !text.contains("Connection:") {
                    text += "\r\nConnection: close";
                }
                text += "\r\n\r\n";
                if text.contains("Content-Length") {
                    text += "hello";
                }
                let address = proxy.address(Port::Lcd);
                let mut stream = TcpStream::connect(address).await.unwrap();
                stream.write_all(text.as_bytes()).await.unwrap();
                let mut answer = Vec::new();
                let _ = stream.read_to_end(&mut answer).await;
                let answer = String::from_utf8_lossy(&answer);
                let status = answer.split(' ').nth(1).map(str::to_string);
                let mut seen =
                    std::mem::take(&mut *nodes[0].seen.lock().unwrap());
                for seen in &mut seen {
                    // One has a random value. Go adds the other for itself.
                    seen.headers.remove("x-request-id");
                    seen.headers.remove("accept-encoding");
                }
                let port = nodes[0].port;
                let seen: Vec<_> = seen
                    .into_iter()
                    .map(|s| {
                        let headers = s.headers.iter().map(|(n, v)| {
                            let own = format!("127.0.0.1:{port}");
                            let v = v.to_str().unwrap().replace(&own, "node");
                            (n.to_string(), v)
                        });
                        let mut headers: Vec<_> = headers.collect();
                        headers.sort();
                        (s.method, s.uri, headers, s.body)
                    })
                    .collect();
                all.push((request, status, seen));
            }
            results.lock().unwrap().push(all);
        }
    })
    .await;
    same(&results.lock().unwrap());
}

/// Memory in MiB (now, highest) and CPU time of a process.
fn usage(id: u32) -> (u64, u64, Duration) {
    let read =
        |file| std::fs::read_to_string(format!("/proc/{id}/{file}")).unwrap();
    let status = read("status");
    let memory = |name| {
        let line = status.lines().find(|l| l.starts_with(name)).unwrap();
        let size = line.split_whitespace().nth(1).unwrap();
        size.parse::<u64>().unwrap() / 1024
    };
    let stat = read("stat");
    let fields = stat.rsplit(") ").next().unwrap().split(' ');
    let ticks = fields.skip(11).take(2).map(|t| t.parse::<u64>().unwrap());
    // The kernel counts in hundredths of a second for user space.
    let time = Duration::from_millis(ticks.sum::<u64>() * 10);
    (memory("VmRSS"), memory("VmHWM"), time)
}

/// Compares programs under the same load. Set `COSMOGUARD_LOAD` to their
/// paths, with commas, and run it with `--release --ignored --nocapture`.
#[tokio::test(flavor = "multi_thread")]
#[ignore]
async fn load() {
    const CLIENTS: usize = 64;
    const LENGTH: Duration = Duration::from_secs(3);
    let programs = std::env::var("COSMOGUARD_LOAD").expect("COSMOGUARD_LOAD");
    let config = "
server: {websocketLimits: {maxConnectionsPerIP: 1000}}
lcd: {default: allow, rules: [{paths: [/cached/*], methods: [GET], \
action: allow, cache: {enable: true, ttl: 1h}}]}
rpc: {default: allow, webSocketEnabled: true, webSocketConnections: 10, \
jsonrpc: {default: allow, rules: [{methods: [status], action: allow, \
cache: {enable: true, ttl: 1h}}]}}
grpc: {default: allow}
evm: {rpc: {default: allow}, ws: {default: allow, webSocketConnections: 10}}
";
    let call = |method: &str| json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": {}});
    let batch: Value = (0..10)
        .map(|id| json!({"jsonrpc": "2.0", "id": id, "method": "block"}))
        .collect();
    let kinds: [(&str, Port, &str, String); 6] = [
        ("GET passed on", Port::Lcd, "/x", String::new()),
        ("GET cached", Port::Lcd, "/cached/1", String::new()),
        ("call passed on", Port::Rpc, "/", call("block").to_string()),
        ("call cached", Port::Rpc, "/", call("status").to_string()),
        ("batch of 10", Port::Rpc, "/", batch.to_string()),
        (
            "WebSocket call",
            Port::Rpc,
            "/websocket",
            call("block").to_string(),
        ),
    ];
    let body = json!({"data": "x".repeat(2000)}).to_string();
    let handler: Handler = Arc::new(move |seen| match seen.method.as_str() {
        "GET" => json_answer(&body),
        _ => echo(seen),
    });
    for program in programs.split(',') {
        let node = Node::start(handler.clone()).await;
        let proxy = Proxy::start(Some(program), config, &[node.clone()]).await;
        let proxy = Arc::new(proxy);
        let id = proxy.child.as_ref().unwrap().id();
        println!("{program}: idle {} MiB", usage(id).0);
        for (name, port, path, body) in &kinds {
            // The first second warms the connections up.
            for (length, print) in
                [(Duration::from_secs(1), false), (LENGTH, true)]
            {
                let before = usage(id).2;
                let start = Instant::now();
                let clients = (0..CLIENTS).map(|_| {
                    let (proxy, body) = (proxy.clone(), body.clone());
                    let (port, path) = (*port, path.to_string());
                    tokio::spawn(async move {
                        let mut times = Vec::new();
                        let mut socket = None;
                        if path == "/websocket" {
                            socket = Some(proxy.socket(port, &path).await);
                        }
                        while start.elapsed() < length {
                            let start = Instant::now();
                            match &mut socket {
                                Some(socket) => {
                                    socket.send(&body).await;
                                    socket.next().await;
                                }
                                None => {
                                    let method = match body.is_empty() {
                                        true => "GET",
                                        false => "POST",
                                    };
                                    let answer = proxy.send(
                                        port,
                                        method,
                                        &path,
                                        &[],
                                        body.clone(),
                                    );
                                    let answer = answer.await;
                                    assert_eq!(answer.status, 200);
                                    assert!(!answer.body.contains("error"));
                                }
                            }
                            times.push(start.elapsed());
                        }
                        times
                    })
                });
                let mut times = Vec::new();
                for client in clients.collect::<Vec<_>>() {
                    times.extend(client.await.unwrap());
                }
                node.seen.lock().unwrap().clear();
                node.messages.lock().unwrap().clear();
                times.sort();
                let at = |part: f64| {
                    times[(times.len() as f64 * part) as usize].as_micros()
                };
                let (memory, highest, after) = usage(id);
                if print {
                    println!(
                        "{name:15} {:6.0}/s  p50 {:5} us  p99 {:6} us  \
                         CPU {:4.0} us each  {memory} MiB, highest {highest}",
                        times.len() as f64 / start.elapsed().as_secs_f64(),
                        at(0.5),
                        at(0.99),
                        (after - before).as_micros() as f64 / times.len() as f64,
                    );
                }
            }
        }
    }
}
