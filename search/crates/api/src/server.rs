//! HTTP transport: URI calls, JSON-RPC calls and the limits on both.

use std::collections::HashMap;
use std::convert::Infallible;
use std::io;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime};

use bytes::Bytes;
use http_body_util::{BodyExt, Full, Limited};
use hyper::body::Incoming;
use hyper::header::{CACHE_CONTROL, CONTENT_TYPE};
use hyper::service::service_fn;
use hyper::{Request, Response, StatusCode};
use hyper_util::rt::{TokioIo, TokioTimer};
use nibiru_search_store::Engine;
use nibiru_search_types::Error;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;
use serde_json::Value;
use tokio::net::TcpListener;
use tokio::sync::{OwnedSemaphorePermit, Semaphore};

use crate::args::Args;
use crate::eth;
use crate::json::encode;
use crate::methods::{Api, Failure, Method, METHODS};
use crate::metrics::{self, Calls};
use crate::slow::{shape, SlowLog};
use crate::target::{LenientTarget, NextRequest};

/// Limits of the Go node.
const MAX_BODY: usize = 1_000_000;
const MAX_BATCH: usize = 10;
const CLIENT_TIMEOUT: Duration = Duration::from_secs(10);
/// Connections to the metrics are served in turn, and Prometheus waits for 10
/// seconds by default, so one of them must not take long.
const SCRAPE_TIME: Duration = Duration::from_secs(2);

/// What Go says when a search runs out of time.
pub(crate) const TIME_LIMIT: &str = "context deadline exceeded";
pub(crate) const BUSY: &str = "too many searches are running, try again";
pub(crate) const REPLIES_FULL: &str =
    "too many replies are being sent, try again";

const PARSE: (i64, &str) = (-32700, "Parse error. Invalid JSON");
const INVALID_REQUEST: (i64, &str) = (-32600, "Invalid Request");
const NOT_FOUND: (i64, &str) = (-32601, "Method not found");
const INVALID_PARAMS: (i64, &str) = (-32602, "Invalid params");
const INTERNAL: (i64, &str) = (-32603, "Internal error");

#[derive(Clone, Copy, Debug)]
pub struct Limits {
    pub connections: usize,
    /// Searches that run at the same time.
    pub searches: usize,
    /// Longest search, and longest wait for a free place.
    pub search_time: Duration,
    /// Longest time to send one reply.
    pub reply_time: Duration,
    /// Bytes of finished replies that may be in memory together.
    pub reply_bytes: usize,
}

pub struct Server<E> {
    pub(crate) api: Api<E>,
    limits: Limits,
    searches: Arc<Semaphore>,
    pub(crate) slow: SlowLog,
    pub(crate) calls: Calls,
    /// One permit for each KiB of `Limits::reply_bytes`.
    replies: Arc<Semaphore>,
}

type Reply = Response<Full<Bytes>>;

/// Smaller bodies are not counted. The connection limit is enough for them.
const SMALL_REPLY: usize = 64 << 10;

/// A result with its share of the memory for replies.
pub(crate) type Held<T> = (T, Option<OwnedSemaphorePermit>);

/// A reply body that gives its memory share back once it is sent or dropped.
struct HeldBody(String, #[allow(dead_code)] Vec<OwnedSemaphorePermit>);

impl AsRef<[u8]> for HeldBody {
    fn as_ref(&self) -> &[u8] {
        self.0.as_bytes()
    }
}

/// Stops the search of a client that went away.
struct Cancel(Arc<AtomicBool>);

impl Drop for Cancel {
    fn drop(&mut self) {
        self.0.store(true, Ordering::Relaxed);
    }
}

impl<E: Engine + 'static> Server<E> {
    pub fn new(api: Api<E>, limits: Limits) -> Arc<Self> {
        let searches = Arc::new(Semaphore::new(limits.searches));
        let replies = Arc::new(Semaphore::new(limits.reply_bytes >> 10));
        Arc::new(Server {
            api,
            limits,
            searches,
            slow: SlowLog::default(),
            calls: Calls::default(),
            replies,
        })
    }

    /// Answers requests until the listener fails.
    pub async fn serve(
        self: Arc<Self>,
        listener: TcpListener,
    ) -> io::Result<()> {
        let connections = Arc::new(Semaphore::new(self.limits.connections));
        loop {
            let place = connections
                .clone()
                .acquire_owned()
                .await
                .expect("never closed");
            let stream = match listener.accept().await {
                Ok((stream, _)) => stream,
                Err(e) => {
                    // Out of file descriptors, or the client left already.
                    eprintln!("accept: {e}");
                    tokio::time::sleep(Duration::from_millis(100)).await;
                    continue;
                }
            };
            let server = self.clone();
            tokio::spawn(async move {
                let (stream, next) =
                    LenientTarget::new(stream, server.limits.reply_time);
                let service = service_fn(|request| {
                    let (server, next) = (server.clone(), next.clone());
                    async move {
                        Ok::<_, Infallible>(server.answer(request, &next).await)
                    }
                });
                // A failed connection concerns only its client.
                let _ = hyper::server::conn::http1::Builder::new()
                    .timer(TokioTimer::new())
                    .header_read_timeout(CLIENT_TIMEOUT)
                    .serve_connection(TokioIo::new(stream), service)
                    .await;
                drop(place);
            });
        }
    }

    /// Answers `GET /metrics` on a port of its own, one connection at a time.
    pub async fn serve_metrics(self: Arc<Self>, listener: TcpListener) {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                tokio::time::sleep(Duration::from_millis(100)).await;
                continue;
            };
            let service = service_fn(|request: Request<Incoming>| {
                let server = self.clone();
                async move {
                    if request.uri().path() != "/metrics" {
                        let page = "404 page not found\n";
                        return Ok::<_, Infallible>(respond(
                            StatusCode::NOT_FOUND,
                            "text/plain",
                            page,
                        ));
                    }
                    let text = tokio::task::spawn_blocking(move || {
                        metrics::text(&server.api, &server.calls)
                    });
                    Ok(match text.await {
                        Ok(Ok(text)) => respond(
                            StatusCode::OK,
                            "text/plain; version=0.0.4",
                            text,
                        ),
                        _ => respond(
                            StatusCode::INTERNAL_SERVER_ERROR,
                            "text/plain",
                            "",
                        ),
                    })
                }
            });
            let connection = hyper::server::conn::http1::Builder::new()
                .keep_alive(false)
                .serve_connection(TokioIo::new(stream), service);
            let _ = tokio::time::timeout(SCRAPE_TIME, connection).await;
        }
    }

    async fn answer(
        self: Arc<Self>,
        request: Request<Incoming>,
        next: &NextRequest,
    ) -> Reply {
        let (head, body) = request.into_parts();
        let body = Limited::new(body, MAX_BODY).collect();
        let body = match tokio::time::timeout(CLIENT_TIMEOUT, body).await {
            Ok(Ok(body)) => {
                next.expect();
                body.to_bytes()
            }
            Ok(Err(e)) => {
                let why = match e.is::<http_body_util::LengthLimitError>() {
                    true => "http: request body too large".to_string(),
                    false => e.to_string(),
                };
                return bad_body(&why);
            }
            Err(_) => return bad_body("i/o timeout"),
        };
        let path = head.uri.path();
        if path == "/" {
            return self.json_rpc(&body).await;
        }
        let Some(method) = METHODS
            .iter()
            .find(|m| path.strip_prefix('/') == Some(m.name))
        else {
            let page = "404 page not found\n";
            return respond(
                StatusCode::NOT_FOUND,
                "text/plain; charset=utf-8",
                page,
            );
        };
        let form = head.headers.get(CONTENT_TYPE).is_some_and(|v| {
            v.as_bytes()
                .starts_with(b"application/x-www-form-urlencoded")
        });
        let query = head.uri.query().unwrap_or_default().as_bytes();
        // The first value counts, and the query before the form.
        let mut values = HashMap::new();
        for source in [query, if form { &body[..] } else { &[] }] {
            for (name, value) in form_urlencoded::parse(source) {
                if !value.is_empty() {
                    values
                        .entry(name.into_owned())
                        .or_insert(value.into_owned());
                }
            }
        }
        let id = Value::from(-1);
        match self.call(method, Args::from_uri(values)).await {
            Ok(((result, cacheable), share)) => {
                let body =
                    HeldBody(success(&id, &result), share.into_iter().collect());
                let mut reply = json(StatusCode::OK, Bytes::from_owner(body));
                if cacheable {
                    cache(&mut reply);
                }
                reply
            }
            Err(failure) => {
                let body = failed(&id, failure, "http params");
                json(StatusCode::INTERNAL_SERVER_ERROR, body)
            }
        }
    }

    async fn json_rpc(self: Arc<Self>, body: &[u8]) -> Reply {
        if body.is_empty() {
            return respond(StatusCode::OK, "text/html", endpoints());
        }
        let calls = match parse_calls(body) {
            Ok(calls) => calls,
            Err(e) => {
                let why = format!("error unmarshaling request: {e}");
                return json(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    error(None, PARSE, &why),
                );
            }
        };
        if calls.len() > MAX_BATCH {
            let why = format!(
                "batch request exceeds maximum ({MAX_BATCH}) allowed number of requests"
            );
            return json(StatusCode::OK, error(None, INVALID_REQUEST, &why));
        }
        let mut cacheable = true;
        let mut replies = Vec::new();
        let mut shares = Vec::new();
        // Bytes of small replies in this batch that have no share yet.
        let mut uncounted = 0;
        // A call without an ID is a notification and gets no reply.
        for call in &calls {
            let Some(id) = &call.id else { continue };
            let method = METHODS.iter().find(|m| m.name == call.method);
            let (mut reply, mut share) = if let Some(method) = method {
                let positional = &method.args[..method.positional];
                let result =
                    match Args::from_json(call.params.as_deref(), positional) {
                        Ok(args) => self.clone().call(method, args).await,
                        Err(e) => {
                            self.calls.count(method.name, Some(&e));
                            Err(Failure::Params(e))
                        }
                    };
                cacheable &= matches!(result, Ok(((_, true), _)));
                match result {
                    Ok(((result, _), share)) => (success(id, &result), share),
                    Err(failure) => (failed(id, failure, "json params"), None),
                }
            } else {
                cacheable = false;
                let reply = eth::reply(
                    self.clone(),
                    id,
                    &call.method,
                    call.params.as_deref(),
                );
                reply
                    .await
                    .unwrap_or_else(|| (error(Some(id), NOT_FOUND, ""), None))
            };
            if share.is_none() {
                uncounted += reply.len();
                match self.share(uncounted) {
                    Ok(None) => {}
                    Ok(held) => (share, uncounted) = (held, 0),
                    Err(failure) => {
                        self.calls.refuse(&call.method, REPLIES_FULL);
                        cacheable = false;
                        uncounted -= reply.len();
                        reply = failed(id, failure, "json params");
                    }
                }
            }
            replies.push(reply);
            shares.extend(share);
        }
        let body = match &replies[..] {
            [] => return Response::default(),
            [_] => replies.remove(0),
            _ => format!("[{}]", replies.join(",")),
        };
        let mut reply =
            json(StatusCode::OK, Bytes::from_owner(HeldBody(body, shares)));
        if cacheable {
            cache(&mut reply);
        }
        reply
    }

    /// Returns the result and whether clients may cache it.
    async fn call(
        self: Arc<Self>,
        method: &'static Method,
        args: Args,
    ) -> Result<Held<(String, bool)>, Failure> {
        let server = self.clone();
        let size = |result: &(String, bool)| result.0.len();
        let result = self.limited(
            method.needs_place(&args),
            size,
            move |deadline, check| {
                let result =
                    server.api.call(method.name, &args, deadline, check);
                // A client that left ends its search with the same error, but earlier.
                if matches!(&result, Err(Failure::Call(e)) if e == TIME_LIMIT)
                    && Instant::now() >= deadline
                {
                    server.slow.write(method.name, || shape(method.name, &args));
                }
                result
            },
        );
        let result = result.await;
        let error = result
            .as_ref()
            .err()
            .map(|(Failure::Call(e) | Failure::Params(e))| e.as_str());
        self.calls.count(method.name, error);
        result
    }

    /// Runs work on a blocking thread. A search holds its place until it
    /// really ends, even if the client leaves, but not while the reply is sent.
    /// Fails if the replies that are being sent use all the memory for them.
    pub(crate) async fn limited<T: Send + 'static>(
        &self,
        search: bool,
        size: impl Fn(&T) -> usize,
        work: impl FnOnce(Instant, &dyn Fn() -> Result<(), Error>) -> Result<T, Failure>
            + Send
            + 'static,
    ) -> Result<Held<T>, Failure> {
        let limit = self.limits.search_time;
        let place = if search {
            let wait = self.searches.clone().acquire_owned();
            match tokio::time::timeout(limit, wait).await {
                Ok(place) => Some(place.expect("never closed")),
                Err(_) => return Err(Failure::Call(BUSY.into())),
            }
        } else {
            None
        };
        let cancel = Cancel(Arc::new(AtomicBool::new(false)));
        let cancelled = cancel.0.clone();
        let deadline = Instant::now() + limit;
        let work = tokio::task::spawn_blocking(move || {
            let _place = place;
            work(deadline, &|| {
                if cancelled.load(Ordering::Relaxed)
                    || Instant::now() >= deadline
                {
                    return Err(Error::Query(TIME_LIMIT.into()));
                }
                Ok(())
            })
        });
        let ended = work.await;
        drop(cancel);
        let result = ended.unwrap_or_else(|_| {
            Err(Failure::Call("the search stopped unexpectedly".into()))
        })?;
        let share = self.share(size(&result))?;
        Ok((result, share))
    }

    /// Reserves memory for a reply, unless it is small.
    fn share(
        &self,
        bytes: usize,
    ) -> Result<Option<OwnedSemaphorePermit>, Failure> {
        if bytes <= SMALL_REPLY {
            return Ok(None);
        }
        // A reply above the whole limit is sent alone.
        let share = bytes.min(self.limits.reply_bytes) >> 10;
        match self.replies.clone().try_acquire_many_owned(share as u32) {
            Ok(share) => Ok(Some(share)),
            Err(_) => Err(Failure::Call(REPLIES_FULL.into())),
        }
    }
}

struct Call {
    id: Option<Value>,
    method: String,
    params: Option<Box<RawValue>>,
}

/// A body is a list of calls or a single call.
fn parse_calls(body: &[u8]) -> Result<Vec<Call>, String> {
    #[derive(Deserialize)]
    struct Raw {
        #[serde(rename = "jsonrpc")]
        _version: Option<String>,
        id: Option<Value>,
        method: Option<String>,
        params: Option<Box<RawValue>>,
    }
    let read = |raw: Option<Raw>| {
        let Some(Raw {
            id, method, params, ..
        }) = raw
        else {
            return Ok(Call {
                id: None,
                method: String::new(),
                params: None,
            });
        };
        let id = match id {
            // Go reads numbers as floats and drops the fraction.
            Some(Value::Number(n)) => {
                Some(Value::from(n.as_f64().unwrap_or_default() as i64))
            }
            Some(Value::String(_)) | None => id,
            Some(other) => {
                let go_type = match other {
                    Value::Bool(_) => "bool",
                    Value::Array(_) => "[]interface {}",
                    _ => "map[string]interface {}",
                };
                return Err(format!(
                    "json-rpc ID ({other}) is of unknown type ({go_type})"
                ));
            }
        };
        Ok(Call {
            id,
            method: method.unwrap_or_default(),
            params,
        })
    };
    if let Ok(list) = serde_json::from_slice::<Option<Vec<Option<Raw>>>>(body) {
        return list.unwrap_or_default().into_iter().map(read).collect();
    }
    let single = serde_json::from_slice(body).map_err(|e| match e.is_eof() {
        true => "unexpected end of JSON input".to_string(),
        false => e.to_string(),
    })?;
    Ok(vec![read(Some(single))?])
}

pub(crate) fn success(id: &Value, result: &str) -> String {
    format!("{}{result}}}", begin_success(id))
}

/// A successful reply up to its result. The result and a brace complete it.
pub(crate) fn begin_success(id: &Value) -> String {
    format!("{{\"jsonrpc\":\"2.0\",\"id\":{},\"result\":", encode(id))
}

fn failed(id: &Value, failure: Failure, source: &str) -> String {
    match failure {
        Failure::Params(e) => {
            let why = format!("error converting {source} to arguments: {e}");
            error(Some(id), INVALID_PARAMS, &why)
        }
        Failure::Call(e) => error(Some(id), INTERNAL, &e),
    }
}

pub(crate) fn error(
    id: Option<&Value>,
    (code, message): (i64, &str),
    data: &str,
) -> String {
    #[derive(Serialize)]
    struct Body<'a> {
        jsonrpc: &'a str,
        #[serde(skip_serializing_if = "Option::is_none")]
        id: Option<&'a Value>,
        error: Details<'a>,
    }
    #[derive(Serialize)]
    struct Details<'a> {
        code: i64,
        message: &'a str,
        #[serde(skip_serializing_if = "str::is_empty")]
        data: &'a str,
    }
    encode(&Body {
        jsonrpc: "2.0",
        id,
        error: Details {
            code,
            message,
            data,
        },
    })
}

fn bad_body(why: &str) -> Reply {
    let why = format!("error reading request body: {why}");
    json(StatusCode::BAD_REQUEST, error(None, INVALID_REQUEST, &why))
}

fn json(status: StatusCode, body: impl Into<Bytes>) -> Reply {
    respond(status, "application/json", body)
}

fn respond(
    status: StatusCode,
    content_type: &'static str,
    body: impl Into<Bytes>,
) -> Reply {
    let now = SystemTime::UNIX_EPOCH.elapsed().map_or(0, |d| d.as_secs());
    Response::builder()
        .status(status)
        .header(CONTENT_TYPE, content_type)
        .header("X-Server-Time", now)
        .body(Full::new(body.into()))
        .expect("the headers are valid")
}

fn cache(reply: &mut Reply) {
    let day = hyper::header::HeaderValue::from_static("public, max-age=86400");
    reply.headers_mut().insert(CACHE_CONTROL, day);
}

/// What a browser gets at the root.
fn endpoints() -> String {
    let mut page = String::from("<html><body><br>Available endpoints:<br>");
    for method in METHODS {
        let args: Vec<_> =
            method.args.iter().map(|a| format!("{a}=_")).collect();
        let link = format!("/{}?{}", method.name, args.join("&"));
        let link = link.trim_end_matches('?');
        page += &format!("<a href=\"{link}\">{link}</a><br>");
    }
    page + "</body></html>"
}

#[cfg(test)]
#[path = "server_test.rs"]
mod tests;
