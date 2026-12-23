//! The HTTP side: URI calls, JSON-RPC calls, and the limits on work.

use std::collections::HashMap;
use std::future::Future;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime};

use axum::body::Body;
use axum::extract::{Request, State};
use axum::http::header::{CACHE_CONTROL, CONTENT_TYPE, HOST};
use axum::http::{HeaderValue, StatusCode};
use axum::response::Response;
use axum::Router;
use nibiru_bft_types::proto::abci;
use serde_json::value::RawValue;
use serde_json::Value;
use tokio::net::TcpListener;
use tokio::sync::{watch, Semaphore};

use crate::blocks::Blocks;
use crate::events::Hub;
use crate::jsonrpc::{encode, reply, BadRequest, Call, RpcError};
use crate::methods::{self, tx_hash, Kind, Method, Output, METHODS};
use crate::results::BroadcastTxCommit;
use crate::transport::{self, read_body, Limits};
use crate::{ws, Args, ChainBackend, Failure, Search};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Config {
    pub http: Limits,
    /// Calls in one JSON-RPC batch.
    pub batch: usize,
    /// Calls and searches that run at the same time. More of them wait.
    pub calls: usize,
    pub searches: usize,
    /// Longest search, and longest wait for a free place.
    pub call_time: Duration,
    /// Clients with a subscription or a `broadcast_tx_commit`.
    pub subscription_clients: usize,
    pub subscriptions_per_client: usize,
    /// Longest wait of `broadcast_tx_commit` for the block.
    pub commit_time: Duration,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            http: Limits::default(),
            batch: 10,
            calls: 64,
            searches: 4,
            call_time: Duration::from_secs(10),
            subscription_clients: 100,
            subscriptions_per_client: 5,
            commit_time: Duration::from_secs(10),
        }
    }
}

/// The consensus RPC of a node.
pub struct Server {
    pub(crate) node: Arc<dyn ChainBackend>,
    search: Option<Arc<dyn Search>>,
    pub(crate) config: Config,
    calls: Arc<Semaphore>,
    searches: Arc<Semaphore>,
    pub(crate) clients: Arc<Clients>,
    pub(crate) hub: Hub,
    /// Set when the node stops. Each WebSocket holds a receiver.
    pub(crate) stopping: watch::Sender<bool>,
}

impl Server {
    /// Without a `search`, the methods that need an index fail.
    pub fn new(
        node: Arc<dyn ChainBackend>,
        search: Option<Arc<dyn Search>>,
        config: Config,
    ) -> Arc<Self> {
        Arc::new(Self {
            node,
            search,
            config,
            calls: Arc::new(Semaphore::new(config.calls)),
            searches: Arc::new(Semaphore::new(config.searches)),
            clients: Arc::default(),
            hub: Hub::default(),
            stopping: watch::Sender::new(false),
        })
    }

    pub fn router(self: &Arc<Self>) -> Router {
        Router::new()
            .route("/websocket", axum::routing::any(ws::upgrade))
            .fallback(http)
            .with_state(self.clone())
    }

    /// Answers requests until the future is dropped.
    pub async fn serve(self: Arc<Self>, listener: TcpListener) {
        transport::serve(listener, self.router(), self.config.http).await
    }

    /// Answers requests until `stop` resolves, tells the subscribers, then ends
    /// as [`transport::serve_until`] does. Each of the two may take
    /// `client_time`: a running `broadcast_tx_commit` keeps its WebSocket.
    pub async fn serve_until(
        self: Arc<Self>,
        listener: TcpListener,
        stop: impl Future<Output = ()>,
    ) {
        let http = self.config.http;
        let told = async {
            stop.await;
            self.stopping.send_replace(true);
            let closed = self.stopping.closed();
            let _ = tokio::time::timeout(http.client_time, closed).await;
        };
        transport::serve_until(listener, self.router(), http, told).await
    }

    /// Runs a method that one reply answers.
    pub(crate) async fn call(
        self: &Arc<Self>,
        method: &'static Method,
        args: Args,
        client: u64,
    ) -> Output {
        match method.kind {
            Kind::Read => {
                self.blocking(&self.calls, move |server, _, _| {
                    methods::call(&*server.node, method.name, &args)
                })
                .await
            }
            Kind::Search => {
                let Some(search) = self.search.clone() else {
                    let why = "transaction indexing is disabled";
                    return Err(Failure::Call(why.into()));
                };
                self.blocking(&self.searches, move |_, deadline, cancelled| {
                    search
                        .call(method.name, &args, deadline, cancelled)
                        .map(Some)
                })
                .await
            }
            Kind::Commit => self.broadcast_tx_commit(args, client).await,
            Kind::Subscription => {
                Err(Failure::Call("needs a WebSocket connection".into()))
            }
        }
    }

    /// Runs `work` on a blocking thread. It keeps its place until it really
    /// ends, even if the client leaves.
    async fn blocking<T: Send + 'static>(
        self: &Arc<Self>,
        places: &Arc<Semaphore>,
        work: impl FnOnce(&Arc<Self>, Instant, &AtomicBool) -> Result<T, Failure>
            + Send
            + 'static,
    ) -> Result<T, Failure> {
        /// Stops the work of a client that left.
        struct Cancel(Arc<AtomicBool>);
        impl Drop for Cancel {
            fn drop(&mut self) {
                self.0.store(true, Ordering::Relaxed);
            }
        }
        let limit = self.config.call_time;
        let wait = places.clone().acquire_owned();
        let Ok(place) = tokio::time::timeout(limit, wait).await else {
            let why = "too many calls are running, try again";
            return Err(Failure::Call(why.into()));
        };
        let cancel = Cancel(Arc::default());
        let cancelled = cancel.0.clone();
        let server = self.clone();
        let deadline = Instant::now() + limit;
        let task = tokio::task::spawn_blocking(move || {
            let _place = place;
            work(&server, deadline, &cancelled)
        });
        let stopped = |_| Failure::Call("the call stopped unexpectedly".into());
        let result = task.await.map_err(stopped).and_then(|r| r);
        drop(cancel);
        result
    }

    async fn broadcast_tx_commit(
        self: &Arc<Self>,
        args: Args,
        client: u64,
    ) -> Output {
        let tx = args.bytes("tx").map_err(Failure::Params)?;
        let _place = self.clients.enter(client, &self.config)?;
        // Listens first, so that the block cannot be missed.
        let mut blocks = Blocks::new(self.node.clone());
        let mut result = BroadcastTxCommit {
            check_tx: Default::default(),
            tx_result: abci::ExecTxResult::default(),
            hash: tx_hash(&tx),
            height: 0,
        };
        let sent = tx.clone();
        let checked = self.blocking(&self.calls, move |server, _, _| {
            Ok(server.node.broadcast_tx(sent)?)
        });
        result.check_tx = checked.await.map_err(|e| match e {
            Failure::Call(why) => {
                Failure::Call(format!("error on broadcastTxCommit: {why}"))
            }
            other => other,
        })?;
        if result.check_tx.code != 0 {
            return Ok(Some(encode(&result)));
        }
        let included = async {
            while let Some(block) = blocks.next().await {
                let at = block.block.txs.iter().position(|t| *t == tx);
                let found = at.and_then(|at| block.results.tx_results.get(at));
                if let Some(found) = found {
                    return Some((found.clone(), block.block.header.height));
                }
            }
            None
        };
        match tokio::time::timeout(self.config.commit_time, included).await {
            Ok(Some((tx_result, height))) => {
                result.tx_result = tx_result;
                result.height = height;
                Ok(Some(encode(&result)))
            }
            Ok(None) => Err(Failure::Call(
                "txSub was canceled (reason: CometBFT exited)".into(),
            )),
            Err(_) => Err(Failure::Call(
                "timed out waiting for tx to be included in a block".into(),
            )),
        }
    }
}

/// Counts what each client waits for, by a number for its connection.
#[derive(Default)]
pub(crate) struct Clients {
    waiting: Mutex<HashMap<u64, usize>>,
}

/// Counts until it is dropped.
pub(crate) struct Place {
    clients: Arc<Clients>,
    client: u64,
}

impl Clients {
    pub fn enter(
        self: &Arc<Self>,
        client: u64,
        config: &Config,
    ) -> Result<Place, Failure> {
        let mut waiting = self.waiting.lock().unwrap();
        if waiting.len() >= config.subscription_clients {
            return Err(Failure::Call(format!(
                "max_subscription_clients {} reached",
                config.subscription_clients
            )));
        }
        let own = waiting.get(&client).copied().unwrap_or_default();
        if own >= config.subscriptions_per_client {
            return Err(Failure::Call(format!(
                "max_subscriptions_per_client {} reached",
                config.subscriptions_per_client
            )));
        }
        waiting.insert(client, own + 1);
        Ok(Place {
            clients: self.clone(),
            client,
        })
    }
}

impl Drop for Place {
    fn drop(&mut self) {
        let mut waiting = self.clients.waiting.lock().unwrap();
        if let Some(own) = waiting.get_mut(&self.client) {
            *own -= 1;
            if *own == 0 {
                waiting.remove(&self.client);
            }
        }
    }
}

async fn http(State(server): State<Arc<Server>>, request: Request) -> Response {
    let mut response = answer(&server, request).await;
    let now = SystemTime::UNIX_EPOCH.elapsed().map_or(0, |d| d.as_secs());
    response.headers_mut().insert("X-Server-Time", now.into());
    response
}

async fn answer(server: &Arc<Server>, request: Request) -> Response {
    let path = request.uri().path().to_string();
    let query = request.uri().query().unwrap_or_default().to_string();
    let host = header(&request, HOST);
    let form = header(&request, CONTENT_TYPE)
        .starts_with("application/x-www-form-urlencoded");
    let client = match request.extensions().get::<transport::Connection>() {
        Some(connection) => client_number(connection.client),
        None => 0,
    };
    let body = match read_body(request).await {
        Ok(body) => body,
        Err(why) => {
            let why = format!("error reading request body: {why}");
            let error = RpcError::invalid_request(why);
            return json(StatusCode::BAD_REQUEST, reply(None, Err(&error)));
        }
    };
    if path == "/" {
        return match body.is_empty() {
            true => respond(StatusCode::OK, "text/html", endpoints(&host)),
            false => json_rpc(server, &body, client).await,
        };
    }
    let Some(method) = path.strip_prefix('/').and_then(Method::find) else {
        return respond(
            StatusCode::NOT_FOUND,
            "text/plain; charset=utf-8",
            "404 page not found\n".into(),
        );
    };
    let id = RawValue::from_string("-1".into()).expect("a number is JSON");
    let error = |status, e: RpcError| json(status, reply(Some(&id), Err(&e)));
    if method.kind == Kind::Subscription {
        return error(StatusCode::NOT_FOUND, RpcError::method_not_found());
    }
    // The first value counts, and the query before the form.
    let mut values = HashMap::new();
    let form = if form { &body[..] } else { &[] };
    for source in [query.as_bytes(), form] {
        for (name, value) in form_urlencoded::parse(source) {
            if !value.is_empty() {
                values.entry(name.into()).or_insert(value.into());
            }
        }
    }
    let args = Args::from_uri(values);
    let cacheable = method.cacheable(&args);
    match server.call(method, args, client).await {
        Ok(result) => {
            let body = success(&id, result.as_deref());
            let mut response = json(StatusCode::OK, body);
            if cacheable {
                cache(&mut response);
            }
            response
        }
        Err(e) => error(
            StatusCode::INTERNAL_SERVER_ERROR,
            to_error(e, "http params"),
        ),
    }
}

async fn json_rpc(server: &Arc<Server>, body: &[u8], client: u64) -> Response {
    let calls = match read_calls(body, server.config.batch) {
        Ok(calls) => calls,
        Err(BadRequest::Json(why)) => {
            let why = format!("error unmarshaling request: {why}");
            let error = reply(None, Err(&RpcError::parse(why)));
            return json(StatusCode::INTERNAL_SERVER_ERROR, error);
        }
        Err(BadRequest::BatchTooLong) => {
            let error = RpcError::invalid_request(format!(
                "batch request exceeds maximum ({}) allowed number of requests",
                server.config.batch
            ));
            return json(StatusCode::OK, reply(None, Err(&error)));
        }
    };
    let mut cacheable = true;
    let mut replies = Vec::new();
    for call in calls {
        let Some(id) = call.id else { continue };
        let method =
            Method::find(&call.method).filter(|m| m.kind != Kind::Subscription);
        let Some(method) = method else {
            cacheable = false;
            replies.push(reply(Some(&id), Err(&RpcError::method_not_found())));
            continue;
        };
        let names = &method.args[..method.positional];
        let result = match Args::from_json(call.params.as_deref(), names) {
            Ok(args) => {
                cacheable &= method.cacheable(&args);
                server.call(method, args, client).await
            }
            Err(e) => Err(Failure::Params(e)),
        };
        cacheable &= !matches!(result, Err(Failure::Params(_)));
        replies.push(match result {
            Ok(result) => success(&id, result.as_deref()),
            Err(e) => reply(Some(&id), Err(&to_error(e, "json params"))),
        });
    }
    let body = match &replies[..] {
        [] => return Response::default(),
        [_] => replies.remove(0),
        _ => format!("[{}]", replies.join(",")),
    };
    let mut response = json(StatusCode::OK, body);
    if cacheable {
        cache(&mut response);
    }
    response
}

/// Reads calls as Go does: `null` is an empty call, and an ID is a string or a
/// whole number.
pub(crate) fn read_calls(
    body: &[u8],
    max_batch: usize,
) -> Result<Vec<Call>, BadRequest> {
    use crate::jsonrpc::Request;
    let mut calls = match Request::parse(body, max_batch)? {
        Request::Single(call) => vec![call],
        Request::Batch(calls) => calls,
    };
    for call in &mut calls {
        let Some(id) = &call.id else { continue };
        let value: Value = serde_json::from_str(id.get()).unwrap_or_default();
        let kind = match value {
            Value::String(text) => {
                // Escaped as Go does.
                let text = RawValue::from_string(encode(&text));
                call.id = Some(text.expect("a string is JSON"));
                continue;
            }
            Value::Number(n) => {
                // Go reads numbers as floats and drops the fraction.
                let whole = n.as_f64().unwrap_or_default() as i64;
                let whole = RawValue::from_string(whole.to_string());
                call.id = Some(whole.expect("a number is JSON"));
                continue;
            }
            Value::Null => "<nil>",
            Value::Bool(_) => "bool",
            Value::Array(_) => "[]interface {}",
            Value::Object(_) => "map[string]interface {}",
        };
        return Err(BadRequest::Json(format!(
            "json-rpc ID ({}) is of unknown type ({kind})",
            id.get()
        )));
    }
    Ok(calls)
}

pub(crate) fn success(id: &RawValue, result: Option<&str>) -> String {
    match result {
        Some(result) => {
            format!("{{\"jsonrpc\":\"2.0\",\"id\":{id},\"result\":{result}}}")
        }
        None => format!("{{\"jsonrpc\":\"2.0\",\"id\":{id}}}"),
    }
}

fn to_error(failure: Failure, source: &str) -> RpcError {
    match failure {
        Failure::Params(e) => RpcError::invalid_params(format!(
            "error converting {source} to arguments: {e}"
        )),
        Failure::Call(e) => RpcError::internal(e),
    }
}

/// Go counts the subscriptions of an address with its port.
pub(crate) fn client_number(client: std::net::SocketAddr) -> u64 {
    use std::hash::{DefaultHasher, Hash, Hasher};
    let mut hasher = DefaultHasher::new();
    client.hash(&mut hasher);
    hasher.finish()
}

fn header(request: &Request, name: axum::http::HeaderName) -> String {
    let value = request.headers().get(name);
    value
        .and_then(|v| v.to_str().ok())
        .unwrap_or_default()
        .into()
}

fn json(status: StatusCode, body: String) -> Response {
    respond(status, "application/json", body)
}

fn respond(status: StatusCode, kind: &'static str, body: String) -> Response {
    let mut response = Response::new(Body::from(body));
    *response.status_mut() = status;
    let kind = HeaderValue::from_static(kind);
    response.headers_mut().insert(CONTENT_TYPE, kind);
    response
}

fn cache(response: &mut Response) {
    let day = HeaderValue::from_static("public, max-age=86400");
    response.headers_mut().insert(CACHE_CONTROL, day);
}

/// What a browser gets at the root.
fn endpoints(host: &str) -> String {
    let host = host.replace('&', "&amp;").replace('"', "&quot;");
    let host = host.replace('<', "&lt;").replace('>', "&gt;");
    let mut page = String::from("<html><body><br>Available endpoints:<br>");
    page += "<br>Endpoints that require arguments:<br>";
    let mut methods: Vec<_> = METHODS.iter().collect();
    methods.sort_by_key(|m| m.name);
    for method in methods {
        let args: Vec<_> =
            method.args.iter().map(|arg| format!("{arg}=_")).collect();
        let link = format!("//{host}/{}?{}", method.name, args.join("&"));
        page += &format!("<a href=\"{link}\">{link}</a></br>");
    }
    page + "</body></html>"
}

#[cfg(test)]
#[path = "server_test.rs"]
pub(crate) mod tests;
