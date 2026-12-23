//! JSON-RPC over HTTP POST and WebSocket, at the same address.

use std::convert::Infallible;
use std::future::Future;
use std::sync::Arc;
use std::time::Duration;

use axum::body::{Body, Bytes};
use axum::extract::ws::rejection::WebSocketUpgradeRejection;
use axum::extract::ws::WebSocketUpgrade;
use axum::extract::State;
use axum::http::header::{CONTENT_LENGTH, CONTENT_TYPE, UPGRADE};
use axum::http::{HeaderMap, Method, Request as HttpRequest, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::post;
use axum::Router;
use futures::future::join_all;
use futures::{stream, FutureExt, StreamExt};
use nibiru_node_rpc::jsonrpc::{reply, RpcError};
use nibiru_node_rpc::transport;
use serde::{Deserialize, Deserializer};
use serde_json::value::RawValue;
use serde_json::Value;
use tokio::net::TcpListener;
use tokio::sync::{OwnedSemaphorePermit, Semaphore};
use tower_http::cors::{Any, CorsLayer};

use crate::api::EthApi;
use crate::subscribe::{self, Heads};

/// Calls of one batch that run at the same time.
const BATCH_AHEAD: usize = 4;
/// Bytes of a reply that are given to a connection at a time.
const CHUNK: usize = 64 << 10;

/// The defaults are those of the Go node, except `requests`, `connections` and
/// `sockets`, which have no limit there.
#[derive(Clone, Debug, PartialEq)]
pub struct ServerLimits {
    /// Bytes in a request.
    pub body: usize,
    /// Calls in a batch.
    pub batch: usize,
    /// Bytes in the replies to a batch.
    pub batch_response: usize,
    /// Time to answer a request, and for a client to send one or to take more of
    /// a reply.
    pub time: Duration,
    /// How long an open connection may wait for its next request.
    pub idle_time: Duration,
    /// Requests at a time. More get status 503.
    pub requests: usize,
    /// Open connections of any kind. More wait to be accepted.
    pub connections: usize,
    /// WebSocket connections. More get status 503.
    pub sockets: usize,
}

impl Default for ServerLimits {
    fn default() -> Self {
        Self {
            body: 5 << 20,
            batch: 1000,
            batch_response: 25_000_000,
            time: Duration::from_secs(30),
            idle_time: Duration::from_secs(120),
            requests: 1024,
            connections: 4096,
            sockets: 500,
        }
    }
}

pub(crate) struct Server {
    api: Arc<EthApi>,
    limits: ServerLimits,
    requests: Arc<Semaphore>,
    sockets: Arc<Semaphore>,
    pub(crate) heads: Heads,
}

/// Serves `api` at every listener until `stop` resolves. Running requests then
/// get `limits.time` to finish, and WebSockets close at once. Each listener has
/// its own `limits.connections`, and they share the other limits.
pub async fn serve(
    listeners: Vec<TcpListener>,
    api: Arc<EthApi>,
    limits: ServerLimits,
    stop: impl Future<Output = ()>,
) {
    let stop = stop.shared();
    let server = Arc::new(Server::new(api, limits));
    let servers = listeners
        .into_iter()
        .map(|listener| accept(listener, server.clone(), stop.clone()));
    // Without listeners it still waits for the stop.
    futures::join!(stop.clone(), join_all(servers));
}

async fn accept(
    listener: TcpListener,
    server: Arc<Server>,
    stop: impl Future<Output = ()>,
) {
    let limits = transport::Limits {
        connections: server.limits.connections,
        body_bytes: server.limits.body,
        client_time: server.limits.time,
        idle_time: server.limits.idle_time,
        ..Default::default()
    };
    transport::serve_until(listener, routes(server), limits, stop).await;
}

fn routes(server: Arc<Server>) -> Router {
    // Web pages call this RPC from any origin, as they do the Go node's.
    let cors = CorsLayer::new()
        .allow_origin(Any)
        .allow_methods([Method::POST])
        .allow_headers([CONTENT_TYPE]);
    Router::new()
        .route("/", post(handle).get(get))
        .layer(cors)
        .with_state(server)
}

async fn handle(
    State(server): State<Arc<Server>>,
    request: HttpRequest<Body>,
) -> Response {
    // Taken before the body is read, so waiting bodies use no memory.
    let Ok(permit) = server.requests.clone().try_acquire_owned() else {
        return StatusCode::SERVICE_UNAVAILABLE.into_response();
    };
    let answer = async {
        let body =
            transport::read_body(request).await.map_err(|why| {
                match why.contains("too large") {
                    true => (StatusCode::PAYLOAD_TOO_LARGE, why),
                    false => (StatusCode::BAD_REQUEST, why),
                }
            })?;
        Ok::<_, (StatusCode, String)>(server.answer(&body).await)
    };
    match tokio::time::timeout(server.limits.time, answer).await {
        Err(_) => StatusCode::REQUEST_TIMEOUT.into_response(),
        Ok(Err(refusal)) => refusal.into_response(),
        Ok(Ok(reply)) => respond(reply, permit),
    }
}

/// The request counts until the client has taken its reply, so replies that
/// wait in memory are bounded too.
fn respond(reply: String, permit: OwnedSemaphorePermit) -> Response {
    let length = reply.len();
    let mut rest = Bytes::from(reply);
    let chunks = std::iter::from_fn(move || {
        let _ = &permit;
        let next = rest.split_to(rest.len().min(CHUNK));
        (!next.is_empty()).then_some(Ok::<_, Infallible>(next))
    });
    let headers = [
        (CONTENT_TYPE, "application/json".to_string()),
        (CONTENT_LENGTH, length.to_string()),
    ];
    (headers, Body::from_stream(stream::iter(chunks))).into_response()
}

/// A WebSocket, or a sign of life for load balancers.
async fn get(
    server: State<Arc<Server>>,
    headers: HeaderMap,
    socket: std::result::Result<WebSocketUpgrade, WebSocketUpgradeRejection>,
) -> Response {
    match socket {
        Ok(socket) => upgrade(server, socket).await,
        Err(e) if headers.contains_key(UPGRADE) => e.into_response(),
        Err(_) => "Nibiru Ethereum JSON-RPC\n".into_response(),
    }
}

async fn upgrade(
    State(server): State<Arc<Server>>,
    socket: WebSocketUpgrade,
) -> Response {
    let Ok(permit) = server.sockets.clone().try_acquire_owned() else {
        return StatusCode::SERVICE_UNAVAILABLE.into_response();
    };
    let most = server.limits.body;
    socket
        .max_message_size(most)
        .max_frame_size(most)
        .on_upgrade(move |socket| async move {
            let _permit = permit;
            subscribe::serve(server, socket).await;
        })
}

/// A call by geth's rules. Those of the BFT RPC in `nibiru_node_rpc` take a
/// null ID for a missing one, and do not check the version.
#[derive(Deserialize)]
pub(crate) struct Call {
    #[serde(default)]
    jsonrpc: String,
    /// `None` is a notification.
    #[serde(default, deserialize_with = "present")]
    pub id: Option<Box<RawValue>>,
    #[serde(default)]
    pub method: String,
    #[serde(default)]
    pub params: Option<Box<RawValue>>,
}

fn present<'de, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<Option<Box<RawValue>>, D::Error> {
    Box::<RawValue>::deserialize(d).map(Some)
}

impl Call {
    pub fn is_valid(&self) -> bool {
        self.jsonrpc == "2.0" && !self.method.is_empty() && self.has_good_id()
    }

    fn has_good_id(&self) -> bool {
        let id = self.id.as_ref().map_or("", |id| id.get());
        !id.starts_with(['{', '['])
    }

    /// For an answer to a call that may be wrong.
    fn id_or_null(&self) -> &RawValue {
        match &self.id {
            Some(id) if self.has_good_id() => id,
            _ => RawValue::NULL,
        }
    }
}

impl Server {
    fn new(api: Arc<EthApi>, limits: ServerLimits) -> Self {
        Self {
            heads: subscribe::follow(&api),
            requests: Arc::new(Semaphore::new(limits.requests)),
            sockets: Arc::new(Semaphore::new(limits.sockets)),
            api,
            limits,
        }
    }

    /// Like `handle`, for a message that is not a request of its own.
    pub(crate) async fn answer_within_limits(&self, body: &[u8]) -> String {
        let Ok(_permit) = self.requests.try_acquire() else {
            return fail(
                RawValue::NULL,
                &RpcError::new(-32005, "too many requests", ""),
            );
        };
        tokio::time::timeout(self.limits.time, self.answer(body))
            .await
            .unwrap_or_else(|_| {
                fail(
                    RawValue::NULL,
                    &RpcError::new(-32002, "request timed out", ""),
                )
            })
    }

    /// The response body. Empty when every call was a notification.
    async fn answer(&self, body: &[u8]) -> String {
        let refuse = |code, message| {
            fail(RawValue::NULL, &RpcError::new(code, message, ""))
        };
        let first = body.iter().find(|b| !b.is_ascii_whitespace());
        if first != Some(&b'[') {
            return match serde_json::from_slice::<&RawValue>(body) {
                Ok(call) => self.call(&read(call)).await.unwrap_or_default(),
                Err(_) => refuse(-32700, "parse error"),
            };
        }
        match serde_json::from_slice::<Vec<&RawValue>>(body) {
            Err(_) => refuse(-32700, "parse error"),
            Ok(calls) if calls.is_empty() => refuse(-32600, "empty batch"),
            Ok(calls) if calls.len() > self.limits.batch => {
                refuse(-32600, "batch too large")
            }
            Ok(calls) => {
                let calls: Vec<_> = calls.into_iter().map(read).collect();
                self.batch(&calls).await
            }
        }
    }

    async fn batch(&self, calls: &[Call]) -> String {
        // Collected first, or the compiler cannot prove that this is `Send`.
        let work: Vec<_> = calls.iter().map(|c| self.call(c)).collect();
        let mut replies = stream::iter(work).buffered(BATCH_AHEAD);
        let mut out = String::new();
        let mut done = 0;
        while let Some(reply) = replies.next().await {
            done += 1;
            let Some(reply) = reply else { continue };
            out.push(if out.is_empty() { '[' } else { ',' });
            out.push_str(&reply);
            if out.len() > self.limits.batch_response {
                break;
            }
        }
        drop(replies);
        // As in geth, the calls that are left get an error and do not run.
        for call in calls[done..].iter().filter(|c| c.id.is_some()) {
            let e = RpcError::new(-32003, "response too large", "");
            out.push(',');
            out.push_str(&fail(call.id_or_null(), &e));
        }
        if !out.is_empty() {
            out.push(']');
        }
        out
    }

    /// `None` for a notification, which gets no reply.
    async fn call(&self, call: &Call) -> Option<String> {
        if !call.is_valid() {
            let e = RpcError::new(-32600, "invalid request", "");
            return Some(fail(call.id_or_null(), &e));
        }
        let id = call.id.as_deref()?;
        let result = match &call.params {
            None => Ok(Value::Null),
            Some(p) => serde_json::from_str(p.get())
                .map_err(crate::error::invalid_params),
        };
        let result = match result {
            Ok(params) => self.api.call(&call.method, &params).await,
            Err(e) => Err(e),
        };
        Some(reply(Some(id), result.as_deref()))
    }
}

/// Something that is not a call becomes one that is not valid.
fn read(call: &RawValue) -> Call {
    serde_json::from_str(call.get()).unwrap_or(Call {
        jsonrpc: String::new(),
        id: None,
        method: String::new(),
        params: None,
    })
}

fn fail(id: &RawValue, error: &RpcError) -> String {
    reply(Some(id), Err(error))
}

#[cfg(test)]
#[path = "server_test.rs"]
mod tests;
