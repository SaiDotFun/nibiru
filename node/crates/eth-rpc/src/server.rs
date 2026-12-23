//! JSON-RPC over HTTP POST and WebSocket, at the same address.

use std::sync::Arc;
use std::time::Duration;

use axum::body::{to_bytes, Body};
use axum::extract::ws::{WebSocket, WebSocketUpgrade};
use axum::extract::State;
use axum::http::header::CONTENT_TYPE;
use axum::http::{Method, Request as HttpRequest, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::post;
use axum::Router;
use futures::{stream, StreamExt};
use nibiru_node_rpc::jsonrpc::{
    encode, reply, BadRequest, Call, Request, RpcError,
};
use serde_json::value::RawValue;
use serde_json::Value;
use tokio::sync::{OwnedSemaphorePermit, Semaphore};
use tower_http::cors::{Any, CorsLayer};

use crate::api::EthApi;
use crate::subscribe::{self, Heads};

/// Calls of one batch that run at the same time.
const BATCH_AHEAD: usize = 8;

/// The defaults are those of the Go node, except `requests` and `sockets`,
/// which have no limit there.
#[derive(Clone, Debug)]
pub struct ServerLimits {
    /// Bytes in a request.
    pub body: usize,
    /// Calls in a batch.
    pub batch: usize,
    /// Bytes in the replies to a batch.
    pub batch_response: usize,
    /// Time to read and answer a request.
    pub time: Duration,
    /// Requests at a time. More get status 503.
    pub requests: usize,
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
            requests: 1024,
            sockets: 500,
        }
    }
}

pub(crate) struct Server {
    api: Arc<EthApi>,
    limits: ServerLimits,
    requests: Semaphore,
    sockets: Arc<Semaphore>,
    pub(crate) heads: Heads,
}

/// Must be called inside a Tokio runtime, because it starts the task that
/// feeds subscriptions.
pub fn router(api: Arc<EthApi>, limits: ServerLimits) -> Router {
    routes(Arc::new(Server::new(api, limits)))
}

fn routes(server: Arc<Server>) -> Router {
    // Web pages call this RPC from any origin, as they do the Go node's.
    let cors = CorsLayer::new()
        .allow_origin(Any)
        .allow_methods([Method::POST])
        .allow_headers([CONTENT_TYPE]);
    Router::new()
        .route("/", post(handle).get(upgrade))
        .layer(cors)
        .with_state(server)
}

async fn handle(
    State(server): State<Arc<Server>>,
    request: HttpRequest<Body>,
) -> Response {
    // Taken before the body is read, so waiting bodies use no memory.
    let Ok(_permit) = server.requests.try_acquire() else {
        return StatusCode::SERVICE_UNAVAILABLE.into_response();
    };
    let answer = async {
        let body = to_bytes(request.into_body(), server.limits.body)
            .await
            .map_err(|_| StatusCode::PAYLOAD_TOO_LARGE)?;
        Ok::<_, StatusCode>(server.answer(&body).await)
    };
    match tokio::time::timeout(server.limits.time, answer).await {
        Err(_) => StatusCode::REQUEST_TIMEOUT.into_response(),
        Ok(Err(status)) => status.into_response(),
        Ok(Ok(reply)) => {
            ([(CONTENT_TYPE, "application/json")], reply).into_response()
        }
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
        .on_upgrade(move |socket| serve(server, socket, permit))
}

async fn serve(
    server: Arc<Server>,
    socket: WebSocket,
    _permit: OwnedSemaphorePermit,
) {
    subscribe::serve(server, socket).await;
}

impl Server {
    fn new(api: Arc<EthApi>, limits: ServerLimits) -> Self {
        Self {
            heads: subscribe::follow(&api),
            requests: Semaphore::new(limits.requests),
            sockets: Arc::new(Semaphore::new(limits.sockets)),
            api,
            limits,
        }
    }

    /// Like `handle`, for a message that is not a request of its own.
    pub(crate) async fn answer_within_limits(&self, body: &[u8]) -> String {
        let Ok(_permit) = self.requests.try_acquire() else {
            return fail(None, &RpcError::new(-32005, "too many requests", ""));
        };
        tokio::time::timeout(self.limits.time, self.answer(body))
            .await
            .unwrap_or_else(|_| {
                fail(None, &RpcError::new(-32002, "request timed out", ""))
            })
    }

    /// The response body. Empty when every call was a notification.
    async fn answer(&self, body: &[u8]) -> String {
        match Request::parse(body, self.limits.batch) {
            Err(BadRequest::Json(e)) => {
                fail(None, &RpcError::new(-32700, "parse error", e))
            }
            Err(BadRequest::BatchTooLong) => {
                fail(None, &RpcError::new(-32600, "batch too large", ""))
            }
            Ok(Request::Single(call)) => {
                self.call(&call).await.unwrap_or_default()
            }
            Ok(Request::Batch(calls)) if calls.is_empty() => {
                fail(None, &RpcError::new(-32600, "empty batch", ""))
            }
            Ok(Request::Batch(calls)) => self.batch(&calls).await,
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
            out.push_str(&fail(call.id.as_deref(), &e));
        }
        if !out.is_empty() {
            out.push(']');
        }
        out
    }

    /// `None` for a notification, which gets no reply.
    async fn call(&self, call: &Call) -> Option<String> {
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
        let result = result.and_then(|value| {
            RawValue::from_string(encode(&value)).map_err(crate::error::failed)
        });
        Some(reply(Some(id), result.as_deref()))
    }
}

fn fail(id: Option<&RawValue>, error: &RpcError) -> String {
    reply(id, Err(error))
}

#[cfg(test)]
#[path = "server_test.rs"]
mod tests;
