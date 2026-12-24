//! The gRPC proxy. It passes messages on without knowing their types, and
//! caches the answers of methods that have a cache rule.

use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering::Relaxed};
use std::sync::Arc;
use std::task::{ready, Context, Poll};
use std::time::{Duration, Instant};

use axum::body::Body;
use bytes::{Bytes, BytesMut};
use http_body_util::BodyExt;
use hyper::body::{Frame, SizeHint};
use hyper::header::{self, HeaderMap, HeaderName, HeaderValue};
use hyper::{Method, Request, Response, StatusCode};
use hyper_util::client::legacy::{connect::HttpConnector, Client};
use hyper_util::rt::{TokioExecutor, TokioIo, TokioTimer};
use percent_encoding::{percent_encode, AsciiSet, CONTROLS};
use tokio::net::TcpListener;
use tracing::{info, warn};

use crate::cache::{Fresh, Front, Got, Key, Put, Share, State};
use crate::config::{Action, Result, Service};
use crate::http::{Cached, Shared, CACHE_HEADER};
use crate::rules::{CachePolicy, Methods, Rule};
use crate::transport::{accept, Stop};
use crate::upstream::{InFlight, Upstream, Upstreams};

const MAX_STREAMS: u32 = 1000;
const SERVER_PING: Duration = Duration::from_secs(120);
const CLIENT_PING: Duration = Duration::from_secs(300);
const PING_LIMIT: Duration = Duration::from_secs(20);
const HANDSHAKE_LIMIT: Duration = Duration::from_secs(10);
const REFRESH_LIMIT: Duration = Duration::from_secs(30);
/// A flag and the length come before each message.
const PREFIX: usize = 5;

const GRPC_STATUS: HeaderName = HeaderName::from_static("grpc-status");
const GRPC_MESSAGE: HeaderName = HeaderName::from_static("grpc-message");

/// The status codes of gRPC that this proxy uses.
mod code {
    pub const OK: u32 = 0;
    pub const CANCELED: u32 = 1;
    pub const INVALID_ARGUMENT: u32 = 3;
    pub const DEADLINE_EXCEEDED: u32 = 4;
    pub const PERMISSION_DENIED: u32 = 7;
    pub const RESOURCE_EXHAUSTED: u32 = 8;
    pub const INTERNAL: u32 = 13;
    pub const UNAVAILABLE: u32 = 14;
}

/// A whole answer to a call with one message on each side.
#[derive(Clone, Debug)]
pub struct GrpcAnswer {
    headers: HeaderMap,
    /// With its prefix.
    message: Bytes,
    trailers: HeaderMap,
}

impl GrpcAnswer {
    fn failure(code: u32, text: &str) -> Self {
        Self {
            headers: status(code, text),
            message: Bytes::new(),
            trailers: HeaderMap::new(),
        }
    }

    fn code(&self) -> u32 {
        status_of(&self.trailers)
            .or_else(|| status_of(&self.headers))
            .unwrap_or(code::INTERNAL)
    }

    fn into_response(self, state: Option<State>) -> Response<Body> {
        let ok = self.code() == code::OK;
        let mut frames = Vec::new();
        if !self.message.is_empty() {
            frames.push(Ok::<_, std::convert::Infallible>(Frame::data(
                self.message,
            )));
        }
        if !self.trailers.is_empty() {
            frames.push(Ok(Frame::trailers(self.trailers)));
        }
        let body = match frames.is_empty() {
            true => Body::empty(),
            false => Body::new(http_body_util::StreamBody::new(
                futures_util::stream::iter(frames),
            )),
        };
        let mut response = Response::new(body);
        *response.headers_mut() = self.headers;
        if let Some(state) = state.filter(|_| ok) {
            let state = HeaderValue::from_static(state.as_str());
            response.headers_mut().insert(CACHE_HEADER, state);
        }
        response
    }
}

fn status_of(headers: &HeaderMap) -> Option<u32> {
    headers.get(&GRPC_STATUS)?.to_str().ok()?.parse().ok()
}

/// The headers of an answer that is only a status. As trailers they mean the
/// same.
fn status(code: u32, text: &str) -> HeaderMap {
    const SPECIAL: &AsciiSet = &CONTROLS.add(b'%');
    let mut headers = HeaderMap::new();
    let grpc = HeaderValue::from_static("application/grpc");
    headers.insert(header::CONTENT_TYPE, grpc);
    headers.insert(GRPC_STATUS, code.into());
    let text = percent_encode(text.as_bytes(), SPECIAL).to_string();
    if let Ok(text) = HeaderValue::from_str(&text) {
        headers.insert(GRPC_MESSAGE, text);
    }
    headers
}

fn failure(code: u32, text: &str) -> Response<Body> {
    GrpcAnswer::failure(code, text).into_response(None)
}

type GrpcClient = Client<HttpConnector, Body>;

pub struct GrpcProxy {
    shared: Arc<Shared>,
    pub upstreams: Arc<Upstreams>,
    client: GrpcClient,
    front: Arc<Front<Arc<GrpcAnswer>, Cached>>,
}

impl GrpcProxy {
    pub fn new(shared: Arc<Shared>) -> Result<Self> {
        let mut connector = HttpConnector::new();
        connector.set_nodelay(true);
        connector.set_connect_timeout(Some(HANDSHAKE_LIMIT));
        let client = Client::builder(TokioExecutor::new())
            .http2_only(true)
            .pool_timer(TokioTimer::new())
            .timer(TokioTimer::new())
            .http2_adaptive_window(true)
            .http2_keep_alive_interval(CLIENT_PING)
            .http2_keep_alive_timeout(PING_LIMIT)
            .build(connector);
        Ok(Self {
            upstreams: Arc::new(Upstreams::new(
                &shared.config,
                Service::Grpc,
                &shared.metrics,
            )?),
            front: Front::new(shared.store.clone()),
            client,
            shared,
        })
    }

    /// Answers calls until the proxy stops.
    pub async fn serve(self: Arc<Self>, listener: TcpListener, mut stop: Stop) {
        loop {
            let (stream, address) = tokio::select! {
                accepted = accept(&listener) => accepted,
                _ = stop.wait() => return,
            };
            let (proxy, mut stop) = (self.clone(), stop.clone());
            let ip = address.ip().to_canonical();
            let service = hyper::service::service_fn(move |request| {
                let proxy = proxy.clone();
                async move {
                    let answer = proxy.answer(request, ip).await;
                    Ok::<_, std::convert::Infallible>(answer)
                }
            });
            tokio::spawn(async move {
                let mut builder = hyper::server::conn::http2::Builder::new(
                    TokioExecutor::new(),
                );
                builder
                    .timer(TokioTimer::new())
                    .adaptive_window(true)
                    .max_concurrent_streams(MAX_STREAMS)
                    .keep_alive_interval(SERVER_PING)
                    .keep_alive_timeout(PING_LIMIT);
                let connection =
                    builder.serve_connection(TokioIo::new(stream), service);
                let mut connection = std::pin::pin!(connection);
                // A failed connection concerns only its client.
                tokio::select! {
                    _ = connection.as_mut() => return,
                    _ = stop.wait() => {
                        connection.as_mut().graceful_shutdown();
                    }
                }
                let _ = connection.await;
            });
        }
    }

    async fn answer(
        self: Arc<Self>,
        request: Request<hyper::body::Incoming>,
        source: std::net::IpAddr,
    ) -> Response<Body> {
        let grpc = request
            .headers()
            .get(header::CONTENT_TYPE)
            .is_some_and(|t| t.as_bytes().starts_with(b"application/grpc"));
        if request.method() != Method::POST || !grpc {
            let mut response = Response::new(Body::empty());
            *response.status_mut() = StatusCode::UNSUPPORTED_MEDIA_TYPE;
            return response;
        }
        let rules = self.shared.rules();
        let method = request.uri().path().to_string();
        let mut matching = rules
            .grpc
            .rules
            .iter()
            .filter(|r| r.matches.matches(&method));
        let rule = matching.clone().next();
        let action = rule.map_or(rules.grpc.default, |r| r.action);
        let log = |action: &str| {
            info!(proxy = "grpc", method, %source, action, "request {action}");
        };
        if rule.is_some_and(|r| r.take(source).is_err()) {
            log("deny");
            return failure(code::RESOURCE_EXHAUSTED, "rate limit exceeded");
        }
        if action == Action::Deny {
            log("deny");
            return failure(code::PERMISSION_DENIED, "permission denied");
        }
        if let Err(why) = check_metadata(request.headers()) {
            log("deny");
            return failure(code::INVALID_ARGUMENT, &why);
        }
        log("allow");
        let rule_id = rule.map_or("default", |r| &r.id);
        let allowing = matching.find(|r| r.action == Action::Allow);
        let cached = allowing.and_then(|r| Some((r, r.cache.as_ref()?)));
        let (head, body) = request.into_parts();
        let max = self.shared.config.grpc.max_recv_msg_size;
        let too_large = Arc::new(AtomicBool::new(false));
        let body = Limited::new(Body::new(body), max, too_large.clone());
        let request = Request::from_parts(head, body);
        match cached {
            None => self.pass(request, rule_id, too_large).await,
            Some((rule, policy)) => {
                self.cached(request, rule, policy, too_large).await
            }
        }
    }

    /// Passes a call on, message by message.
    async fn pass(
        &self,
        request: Request<Limited>,
        rule: &str,
        too_large: Arc<AtomicBool>,
    ) -> Response<Body> {
        let request = request.map(Body::new);
        let (upstream, busy, answer) = match self.send(request, rule).await {
            Ok(sent) => sent,
            Err(answer) if !too_large.load(Relaxed) => {
                return answer.into_response(None);
            }
            Err(_) => return failure(code::RESOURCE_EXHAUSTED, TOO_LARGE),
        };
        let (mut head, body) = answer.into_parts();
        head.headers.remove(header::CONTENT_LENGTH);
        let limit = self.shared.config.grpc.max_send_msg_size;
        let mut watch = Watch {
            body: Limited::new(body, limit, Arc::default()),
            ended: false,
            too_large,
            upstream,
            _busy: busy,
        };
        if let Some(code) = status_of(&head.headers) {
            watch.end(code);
        }
        Response::from_parts(head, Body::new(watch))
    }

    async fn send(
        &self,
        mut request: Request<Body>,
        rule: &str,
    ) -> std::result::Result<(Arc<Upstream>, InFlight, Response<Body>), GrpcAnswer>
    {
        let unavailable =
            |text: &str| GrpcAnswer::failure(code::UNAVAILABLE, text);
        let Some(upstream) = self.upstreams.pick(&[]) else {
            return Err(unavailable("no upstream available"));
        };
        self.shared
            .metrics
            .upstream_requests
            .with_label_values(&[Service::Grpc.name(), &upstream.name, rule])
            .inc();
        let path = request.uri().path();
        let uri = format!("http://{}{path}", upstream.target.authority);
        *request.uri_mut() = uri.parse().map_err(|_| {
            GrpcAnswer::failure(code::INTERNAL, "malformed method name")
        })?;
        let headers = request.headers_mut();
        headers.remove(header::HOST);
        headers.remove(header::CONTENT_LENGTH);
        headers.insert(header::TE, HeaderValue::from_static("trailers"));
        let busy = upstream.begin();
        /// A client that leaves says nothing about the upstream.
        struct Left<'a>(Option<&'a Upstream>);
        impl Drop for Left<'_> {
            fn drop(&mut self) {
                if let Some(upstream) = self.0 {
                    upstream.record_neutral();
                }
            }
        }
        let mut left = Left(Some(&upstream));
        let answer = self.client.request(request).await;
        left.0 = None;
        drop(left);
        match answer {
            Ok(answer) if answer.status() == StatusCode::OK => {
                Ok((upstream, busy, answer.map(Body::new)))
            }
            Ok(answer) => {
                upstream.record(false);
                let text = format!(
                    "unexpected HTTP status code received from server: {}",
                    answer.status()
                );
                Err(unavailable(&text))
            }
            Err(error) => {
                warn!(upstream = &*upstream.name, %error, "grpc upstream");
                upstream.record(false);
                Err(unavailable("connection error"))
            }
        }
    }

    async fn cached(
        self: Arc<Self>,
        request: Request<Limited>,
        rule: &Rule<Methods>,
        policy: &CachePolicy,
        too_large: Arc<AtomicBool>,
    ) -> Response<Body> {
        let limit = self.shared.config.cache.grpc_foreground_fetch_timeout;
        let (head, body) = request.into_parts();
        let whole = tokio::time::timeout(limit, body.collect()).await;
        let message = match whole {
            Ok(Ok(body)) => body.to_bytes(),
            _ if too_large.load(Relaxed) => {
                return failure(code::RESOURCE_EXHAUSTED, TOO_LARGE);
            }
            Ok(Err(_)) => return failure(code::CANCELED, "context canceled"),
            Err(_) => {
                return failure(code::DEADLINE_EXCEEDED, DEADLINE);
            }
        };
        let method = head.uri.path().to_string();
        let build = {
            let (uri, headers) = (head.uri.clone(), head.headers.clone());
            let message = message.clone();
            move || {
                let mut request = Request::new(Body::from(message.clone()));
                *request.method_mut() = Method::POST;
                *request.version_mut() = hyper::Version::HTTP_2;
                *request.uri_mut() = uri.clone();
                *request.headers_mut() = headers.clone();
                request
            }
        };
        if !is_one_message(&message) {
            // Not a call that a cache can answer.
            let request = build();
            let limited =
                Limited::new(request.into_body(), usize::MAX, too_large.clone());
            let mut request = Request::new(limited);
            *request.method_mut() = Method::POST;
            *request.uri_mut() = head.uri;
            *request.headers_mut() = head.headers;
            return self.pass(request, &rule.id, too_large).await;
        }
        let key = self.key(&method, &head.headers, &message, rule, policy);
        let fetch = |refresh| {
            let limit = if refresh { REFRESH_LIMIT } else { limit };
            let (proxy, request) = (self.clone(), build());
            let (rule, stale) = (rule.id.clone(), policy.stale);
            async move {
                let answer = proxy.fetch(request, &rule, limit).await;
                let whole = Arc::new(answer);
                let good =
                    whole.code() == code::OK && whole.message.len() > PREFIX;
                Fresh {
                    share: match good {
                        true => Share::Store(put(&whole, stale)),
                        false => Share::No,
                    },
                    whole,
                    timed_out: false,
                }
            }
        };
        let from_cache = |cached: Cached, state| match cached {
            Cached::Grpc(answer) => {
                GrpcAnswer::clone(&answer).into_response(Some(state))
            }
            // Its key has the name of another proxy.
            _ => failure(code::INTERNAL, "cache"),
        };
        if let Some(found) = self.front.look(key, policy, &fetch) {
            return from_cache(found.value, found.state);
        }
        let got = match policy.coalesce {
            true => self.front.fetch(key, policy, &fetch).await,
            false => Got::Alone,
        };
        let miss = Some(State::Miss);
        match got {
            Got::Found(found) => from_cache(found.value, found.state),
            Got::Own(whole) | Got::Shared(whole, _) => {
                GrpcAnswer::clone(&whole).into_response(miss)
            }
            Got::Alone => {
                let fresh = fetch(false).await;
                if let Share::Store(put) = fresh.share {
                    self.shared.store.set(key, put, policy.ttl);
                }
                GrpcAnswer::clone(&fresh.whole).into_response(miss)
            }
            // The config allows no cooldown here.
            Got::Cooldown(..) | Got::Lost => {
                failure(code::UNAVAILABLE, "upstream error")
            }
        }
    }

    fn key(
        &self,
        method: &str,
        headers: &HeaderMap,
        message: &Bytes,
        rule: &Rule<Methods>,
        policy: &CachePolicy,
    ) -> Key {
        let encodings = [
            HeaderName::from_static("grpc-encoding"),
            HeaderName::from_static("grpc-accept-encoding"),
        ];
        let named = encodings.iter().chain(&policy.key_headers);
        let more: Vec<Vec<&[u8]>> = named
            .map(|name| {
                headers.get_all(name).iter().map(|v| v.as_bytes()).collect()
            })
            .collect();
        let message = (!policy.method_only).then_some(message);
        let parts = (rule.fingerprint, method, more, message);
        self.shared.store.key(Service::Grpc.name(), parts)
    }

    async fn fetch(
        &self,
        request: Request<Body>,
        rule: &str,
        limit: Duration,
    ) -> GrpcAnswer {
        let deadline = Instant::now() + limit;
        let work = async {
            let (upstream, _busy, answer) = match self.send(request, rule).await
            {
                Ok(sent) => sent,
                Err(answer) => return answer,
            };
            let limit = self.shared.config.grpc.max_send_msg_size;
            let too_large = Arc::new(AtomicBool::new(false));
            let (head, body) = answer.into_parts();
            let body = Limited::new(body, limit, too_large.clone());
            let answer = match body.collect().await {
                Ok(body) => {
                    let trailers = body.trailers().cloned();
                    GrpcAnswer {
                        headers: head.headers,
                        message: body.to_bytes(),
                        trailers: trailers.unwrap_or_default(),
                    }
                }
                Err(_) if too_large.load(Relaxed) => {
                    GrpcAnswer::failure(code::RESOURCE_EXHAUSTED, TOO_LARGE)
                }
                Err(_) => {
                    GrpcAnswer::failure(code::UNAVAILABLE, "connection error")
                }
            };
            record(&upstream, answer.code());
            answer
        };
        match tokio::time::timeout_at(deadline.into(), work).await {
            Ok(answer) => answer,
            Err(_) => GrpcAnswer::failure(code::DEADLINE_EXCEEDED, DEADLINE),
        }
    }
}

const TOO_LARGE: &str = "grpc: received message larger than max";
const DEADLINE: &str = "context deadline exceeded";

fn put(answer: &Arc<GrpcAnswer>, stale: Duration) -> Put<Cached> {
    let size = |headers: &HeaderMap| {
        let sizes = headers.iter().map(|(n, v)| n.as_str().len() + v.len());
        sizes.sum::<usize>()
    };
    Put {
        cost: answer.message.len()
            + size(&answer.headers)
            + size(&answer.trailers)
            + 64,
        stale,
        value: Cached::Grpc(answer.clone()),
    }
}

/// Tells the breaker of an upstream how a call ended.
fn record(upstream: &Upstream, status: u32) {
    match status {
        code::CANCELED | code::DEADLINE_EXCEEDED => upstream.record_neutral(),
        // What the client asked for was wrong, or is not there.
        code::OK | 3 | 5..=9 | 11 | 12 | 16 => upstream.record(true),
        _ => upstream.record(false),
    }
}

/// The same limits as in Go's gRPC library.
fn check_metadata(headers: &HeaderMap) -> std::result::Result<(), String> {
    for (name, value) in headers {
        let name = name.as_str();
        let legal = |b: u8| {
            b.is_ascii_lowercase() || b.is_ascii_digit() || b"-_.".contains(&b)
        };
        if !name.bytes().all(legal) {
            return Err(format!(
                "metadata key {name:?} contains illegal characters not in \
                 [0-9a-z-_.]"
            ));
        }
        let printable = |b: &u8| (0x20..=0x7e).contains(b);
        if !name.ends_with("-bin") && !value.as_bytes().iter().all(printable) {
            return Err(format!(
                "metadata key {name:?} contains value with non-printable \
                 ASCII characters"
            ));
        }
    }
    Ok(())
}

fn message_length(prefix: &[u8]) -> usize {
    let length = [prefix[1], prefix[2], prefix[3], prefix[4]];
    u32::from_be_bytes(length) as usize
}

fn is_one_message(body: &[u8]) -> bool {
    body.len() >= PREFIX && body.len() - PREFIX == message_length(body)
}

type BoxError = Box<dyn std::error::Error + Send + Sync>;

/// Ends a stream when one of its messages is too large.
struct Limited {
    body: Body,
    max: usize,
    /// Tells the other side of the call why the stream ended.
    too_large: Arc<AtomicBool>,
    prefix: BytesMut,
    /// What is still missing of the current message.
    rest: usize,
}

impl Limited {
    fn new(body: Body, max: usize, too_large: Arc<AtomicBool>) -> Self {
        Self {
            body,
            max,
            too_large,
            prefix: BytesMut::new(),
            rest: 0,
        }
    }

    fn fits(&mut self, mut data: &[u8]) -> bool {
        while !data.is_empty() {
            if self.rest > 0 {
                let n = self.rest.min(data.len());
                self.rest -= n;
                data = &data[n..];
                continue;
            }
            let n = (PREFIX - self.prefix.len()).min(data.len());
            self.prefix.extend_from_slice(&data[..n]);
            data = &data[n..];
            if self.prefix.len() == PREFIX {
                self.rest = message_length(&self.prefix);
                self.prefix.clear();
                if self.rest > self.max {
                    return false;
                }
            }
        }
        true
    }
}

impl hyper::body::Body for Limited {
    type Data = Bytes;
    type Error = BoxError;

    fn poll_frame(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<std::result::Result<Frame<Bytes>, BoxError>>> {
        let frame = ready!(Pin::new(&mut self.body).poll_frame(cx));
        if let Some(data) =
            frame.as_ref().and_then(|f| f.as_ref().ok()?.data_ref())
        {
            if !self.fits(data) {
                self.too_large.store(true, Relaxed);
                return Poll::Ready(Some(Err(TOO_LARGE.into())));
            }
        }
        Poll::Ready(frame.map(|f| f.map_err(Into::into)))
    }

    fn is_end_stream(&self) -> bool {
        self.body.is_end_stream()
    }

    fn size_hint(&self) -> SizeHint {
        self.body.size_hint()
    }
}

/// The messages of an answer. It ends with a status in any case.
struct Watch {
    body: Limited,
    ended: bool,
    /// A message of the client was too large.
    too_large: Arc<AtomicBool>,
    upstream: Arc<Upstream>,
    _busy: InFlight,
}

impl Watch {
    fn end(&mut self, code: u32) {
        if !std::mem::replace(&mut self.ended, true) {
            record(&self.upstream, code);
        }
    }
}

impl Drop for Watch {
    fn drop(&mut self) {
        // The client left before the end.
        self.end(code::CANCELED);
    }
}

impl hyper::body::Body for Watch {
    type Data = Bytes;
    type Error = std::convert::Infallible;

    fn poll_frame(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<std::result::Result<Frame<Bytes>, Self::Error>>> {
        if self.ended {
            return Poll::Ready(None);
        }
        let failed = match ready!(Pin::new(&mut self.body).poll_frame(cx)) {
            Some(Ok(frame)) => {
                if let Some(trailers) = frame.trailers_ref() {
                    self.end(status_of(trailers).unwrap_or(code::INTERNAL));
                }
                return Poll::Ready(Some(Ok(frame)));
            }
            _ if self.too_large.load(Relaxed) => {
                self.end(code::RESOURCE_EXHAUSTED);
                (code::RESOURCE_EXHAUSTED, TOO_LARGE)
            }
            Some(Err(_)) if self.body.too_large.load(Relaxed) => {
                self.end(code::RESOURCE_EXHAUSTED);
                (code::RESOURCE_EXHAUSTED, TOO_LARGE)
            }
            _ => {
                self.end(code::UNAVAILABLE);
                (code::UNAVAILABLE, "connection error")
            }
        };
        let mut trailers = status(failed.0, failed.1);
        trailers.remove(header::CONTENT_TYPE);
        Poll::Ready(Some(Ok(Frame::trailers(trailers))))
    }

    fn is_end_stream(&self) -> bool {
        self.ended
    }
}
