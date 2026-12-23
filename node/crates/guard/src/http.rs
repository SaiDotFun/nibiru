//! The proxy for LCD, RPC and EVM RPC requests: rules, limits and the cache.

use std::net::IpAddr;
use std::pin::Pin;
use std::sync::{Arc, RwLock};
use std::task::{ready, Context, Poll};
use std::time::{Duration, Instant};

use axum::body::Body;
use axum::extract::{Extension, Request, State as Shares};
use axum::response::Response;
use axum::Router;
use bytes::Bytes;
use hyper::body::{Body as _, Frame, Incoming, SizeHint};
use hyper::header::{self, HeaderMap, HeaderName, HeaderValue};
use hyper::http::request::Parts;
use hyper::{Method, StatusCode};
use percent_encoding::percent_decode_str;
use prometheus::HistogramVec;
use tracing::info;

use crate::admission::{accepted_encodings, age, kept, stale_window, storable};
use crate::cache::{
    budget, container_memory, Found, Fresh, Front, Got, Key, Put, Share, State,
    Store,
};
use crate::config::{Action, Config, Result, Service};
use crate::cors::CorsPolicy;
use crate::grpc::GrpcAnswer;
use crate::jsonrpc::{Answer, CallProxy};
use crate::metrics::Metrics;
use crate::query::{valid_escapes, Query};
use crate::rules::{
    source_ip, CachePolicy, CachedErrors, HttpMatch, HttpView, Rule, Rules,
    Section,
};
use crate::transport::{BadBody, Client};
use crate::upstream::{
    Broken, Fetched, Forward, HttpClient, InFlight, Outcome, Pool, Reply, Whole,
    MAX_ANSWER,
};
use crate::ws::WsProxy;

/// What all proxies of the process share.
pub struct Shared {
    pub config: Config,
    rules: RwLock<Arc<Rules>>,
    pub store: Arc<Store<Cached>>,
    pub metrics: Metrics,
    pub cors: Option<CorsPolicy>,
    pub client: HttpClient,
}

/// One entry of the cache.
#[derive(Clone)]
pub enum Cached {
    Http(Arc<HttpAnswer>),
    Call(Arc<Answer>),
    Grpc(Arc<GrpcAnswer>),
}

/// An HTTP answer that can be given to other clients.
pub struct HttpAnswer {
    status: StatusCode,
    headers: HeaderMap,
    body: Bytes,
    /// How old the answer was already when it came.
    age: Option<u64>,
}

impl Shared {
    pub fn new(
        config: Config,
        metrics: Metrics,
        client: HttpClient,
    ) -> Result<Self> {
        let evictions = metrics.evictions.clone();
        let memory = &config.cache.memory;
        Ok(Self {
            rules: RwLock::new(Arc::new(Rules::new(&config, None)?)),
            store: Arc::new(Store::new(
                budget(memory, container_memory()),
                memory.max_items,
                move |owner| evictions.with_label_values(&[owner]).inc(),
            )),
            cors: CorsPolicy::new(&config.cors)?,
            config,
            metrics,
            client,
        })
    }

    pub fn rules(&self) -> Arc<Rules> {
        self.rules.read().unwrap().clone()
    }

    pub fn set_rules(&self, rules: Rules) {
        *self.rules.write().unwrap() = Arc::new(rules);
    }

    /// How long a fetch may take. A refresh has nobody who waits for it.
    pub fn fetch_limit(&self, refresh: bool) -> Duration {
        match refresh {
            true => REFRESH_LIMIT,
            false => self.config.cache.http_foreground_fetch_timeout,
        }
    }
}

const REFRESH_LIMIT: Duration = Duration::from_secs(30);

pub const CACHE_HEADER: HeaderName =
    HeaderName::from_static("x-cosmoguard-cache");
const REQUEST_ID: HeaderName = HeaderName::from_static("x-request-id");

pub fn set_state(response: &mut Response, state: State) {
    let state = HeaderValue::from_static(state.as_str());
    response.headers_mut().insert(CACHE_HEADER, state);
}

/// A request that passed the first checks.
pub struct Exchange {
    pub start: Instant,
    pub method: Method,
    /// Path and query as the client sent them.
    target: String,
    path: String,
    query: Query,
    pub host: HeaderValue,
    pub headers: HeaderMap,
    peer: IpAddr,
    pub source: IpAddr,
    pub rule: Arc<str>,
    pub upstream: Option<Arc<str>>,
}

impl Exchange {
    pub fn origin(&self) -> Option<&HeaderValue> {
        self.headers.get(header::ORIGIN).filter(|o| !o.is_empty())
    }

    /// `refresh`: for the cache, and not for this client.
    pub fn forward(&self, body: Bytes, refresh: bool) -> Forward {
        let target = match self.query.clean {
            true => self.target.clone(),
            // What Go cannot read could mean something else to the upstream.
            false => {
                let path = self.target.split('?').next().unwrap_or("/");
                format!("{path}?{}", self.query.sorted())
            }
        };
        let mut headers = self.headers.clone();
        if refresh {
            // It wants the whole answer, whatever the client has already.
            for name in [
                header::IF_MATCH,
                header::IF_NONE_MATCH,
                header::IF_MODIFIED_SINCE,
                header::IF_UNMODIFIED_SINCE,
                header::IF_RANGE,
                header::RANGE,
            ] {
                headers.remove(name);
            }
        }
        Forward {
            body,
            ..Forward::new(
                self.method.clone(),
                target,
                self.host.clone(),
                headers,
                self.peer,
            )
        }
    }
}

pub struct HttpProxy {
    pub service: Service,
    pub shared: Arc<Shared>,
    pub pool: Arc<Pool>,
    pub section: fn(&Rules) -> &Section<HttpMatch>,
    /// Answers `POST /`.
    pub calls: Option<Arc<CallProxy>>,
    /// Answers `GET` on this path.
    pub ws: Option<(&'static str, Arc<WsProxy>)>,
    durations: HistogramVec,
    front: Arc<Front<Arc<Fetched>, Cached>>,
}

impl HttpProxy {
    pub fn new(
        service: Service,
        shared: Arc<Shared>,
        pool: Arc<Pool>,
        section: fn(&Rules) -> &Section<HttpMatch>,
    ) -> Self {
        let labels = [
            "method",
            "status_code",
            "cache",
            "action",
            "rule_id",
            "upstream",
        ];
        Self {
            durations: shared.metrics.durations(service.name(), &labels),
            front: Front::new(shared.store.clone()),
            service,
            shared,
            pool,
            section,
            calls: None,
            ws: None,
        }
    }

    pub fn router(self) -> Router {
        Router::new().fallback(handle).with_state(Arc::new(self))
    }

    async fn answer(
        self: Arc<Self>,
        client: Client,
        mut parts: Parts,
        body: Body,
    ) -> Response {
        let shared = &self.shared;
        let cors = shared.cors.as_ref();
        if let Some((status, headers)) =
            cors.and_then(|c| c.preflight(&parts.method, &parts.headers))
        {
            let mut response = empty(status);
            *response.headers_mut() = headers;
            return response;
        }
        let max_body = shared.config.server.max_request_body();
        let length = parts
            .headers
            .get(header::CONTENT_LENGTH)
            .and_then(|v| v.to_str().ok()?.parse::<u64>().ok());
        if length.is_some_and(|l| l > max_body as u64) {
            return error(StatusCode::PAYLOAD_TOO_LARGE, TOO_LARGE);
        }
        let path = parts.uri.path();
        if !valid_escapes(path) {
            return error(StatusCode::BAD_REQUEST, "400 Bad Request");
        }
        let rules = shared.rules();
        let host = match parts.uri.authority() {
            Some(a) => HeaderValue::from_str(a.as_str()).ok(),
            None => parts.headers.get(header::HOST).cloned(),
        };
        let mut exchange = Exchange {
            start: client.since,
            method: parts.method.clone(),
            target: match parts.uri.query() {
                Some(query) => format!("{path}?{query}"),
                None => path.to_string(),
            },
            path: percent_decode_str(path).decode_utf8_lossy().into_owned(),
            query: Query::parse(parts.uri.query().unwrap_or("")),
            host: host.unwrap_or(HeaderValue::from_static("")),
            peer: client.address.ip().to_canonical(),
            source: source_ip(
                client.address.ip(),
                &parts.headers,
                &rules.trusted_proxies,
            ),
            headers: parts.headers.clone(),
            rule: "default".into(),
            upstream: None,
        };
        let section = (self.section)(&rules);
        let view = HttpView {
            method: exchange.method.as_str(),
            path: &exchange.path,
            query: &exchange.query,
            headers: &exchange.headers,
            source: exchange.source,
        };
        let rule = section.rules.iter().find(|r| r.matches.matches(&view));
        if let Some(rule) = rule {
            exchange.rule = rule.id.clone();
        }
        if rule.is_some_and(|r| r.action == Action::Deny) {
            return self.deny(&exchange);
        }
        if let Some(Err(wait)) = rule.map(|r| r.take(exchange.source)) {
            return self.too_many(&exchange, wait);
        }
        // These have rules of their own. Only a rule can close them here.
        let is =
            |method, path| exchange.method == method && exchange.path == path;
        if let Some((_, ws)) = self.ws.as_ref().filter(|w| is(Method::GET, w.0))
        {
            return ws.upgrade(client, &mut parts, exchange).await;
        }
        let call = self.calls.as_ref().filter(|_| is(Method::POST, "/"));
        if call.is_none() && rule.is_none() && section.default == Action::Deny {
            return self.deny(&exchange);
        }
        let body = match client.read(body, max_body).await {
            Ok(body) => body,
            // Only its text differs, as in Go.
            Err(BadBody::TooLarge) if call.is_some() => {
                return plain(StatusCode::PAYLOAD_TOO_LARGE, TOO_LARGE);
            }
            Err(BadBody::TooLarge) => {
                return error(StatusCode::PAYLOAD_TOO_LARGE, TOO_LARGE);
            }
            Err(BadBody::Broken) => {
                return error(
                    StatusCode::BAD_REQUEST,
                    "error reading request body",
                );
            }
        };
        if let Some(calls) = call {
            return calls.answer(exchange, body, &rules).await;
        }
        let policy = rule.and_then(|r| Some((r, r.cache.as_ref()?)));
        match policy {
            Some((rule, policy)) => {
                self.cached(exchange, body, rule, policy).await
            }
            None => self.pass(exchange, body, None).await,
        }
    }

    fn deny(&self, exchange: &Exchange) -> Response {
        let status = StatusCode::UNAUTHORIZED;
        self.record(exchange, status, State::Miss, Action::Deny, "denied");
        plain(status, "unauthorized")
    }

    fn too_many(&self, exchange: &Exchange, wait: Duration) -> Response {
        let status = StatusCode::TOO_MANY_REQUESTS;
        let text = "rate-limited";
        self.record(exchange, status, State::Miss, Action::Deny, text);
        let mut response = plain(status, "rate limit exceeded");
        let wait = seconds_up(wait).max(1).into();
        response.headers_mut().insert(header::RETRY_AFTER, wait);
        response
    }

    /// Hands the request to an upstream and streams the answer. With a policy
    /// it also stores the answer if it is small enough.
    async fn pass(
        &self,
        mut exchange: Exchange,
        body: Bytes,
        store: Option<(Key, &CachePolicy)>,
    ) -> Response {
        let forward = exchange.forward(body, false);
        let reply = self.pool.send(&forward, &exchange.rule, None).await;
        exchange.upstream = reply.upstream.clone();
        let response = match store {
            None => stream(reply, None),
            Some((key, policy)) => {
                let origin = exchange.origin().is_some();
                let store = self.shared.store.clone();
                let policy = policy.clone();
                let end = move |whole: &Whole| {
                    if let Some(put) = shareable(whole, &policy, origin) {
                        store.set(key, put, policy.ttl);
                    }
                };
                let mut response = stream(reply, Some(Box::new(end)));
                if exchange.upstream.is_some() {
                    set_state(&mut response, State::Miss);
                }
                response
            }
        };
        let status = response.status();
        self.record(&exchange, status, State::Miss, Action::Allow, "allowed");
        response
    }

    async fn cached(
        &self,
        mut exchange: Exchange,
        body: Bytes,
        rule: &Rule<HttpMatch>,
        policy: &CachePolicy,
    ) -> Response {
        let key = self.key(&exchange, &body, rule.fingerprint, policy);
        let origin = exchange.origin().is_some();
        let fetch = |refresh| {
            let forward = exchange.forward(body.clone(), refresh);
            let (pool, policy) = (self.pool.clone(), policy.clone());
            let limit = self.shared.fetch_limit(refresh);
            let rule = exchange.rule.clone();
            async move {
                let fetched = pool.fetch(&forward, &rule, limit).await;
                let share = match &fetched.answer {
                    Err(_) => Share::Waiting,
                    Ok(whole) => shareable(whole, &policy, origin)
                        .map_or(Share::No, Share::Store),
                };
                Fresh {
                    timed_out: fetched.timed_out,
                    whole: Arc::new(fetched),
                    share,
                }
            }
        };
        if let Some(found) = self.front.look(key, policy, fetch) {
            return self.give(&exchange, found, true);
        }
        if !policy.coalesce {
            return self.pass(exchange, body, Some((key, policy))).await;
        }
        let got = self.front.fetch(key, policy, fetch).await;
        match got {
            Got::Found(found) => self.give(&exchange, found, true),
            Got::Shared(whole, Some(value)) => {
                exchange.upstream = whole.upstream.clone();
                let found = Found {
                    value,
                    state: State::Miss,
                    age: Duration::ZERO,
                };
                self.give(&exchange, found, false)
            }
            Got::Own(whole) | Got::Shared(whole, None) => {
                exchange.upstream = whole.upstream.clone();
                match &whole.answer {
                    Ok(whole) => self.whole(&exchange, whole),
                    Err(why) => self.broken(&exchange, *why),
                }
            }
            // It was meant for one client only.
            Got::Alone => self.pass(exchange, body, Some((key, policy))).await,
            Got::Cooldown(until, whole) => {
                exchange.upstream = whole.and_then(|w| w.upstream.clone());
                let status = StatusCode::GATEWAY_TIMEOUT;
                let mut response = error(status, COOLDOWN);
                cooldown_headers(response.headers_mut(), until);
                let action = Action::Allow;
                self.record(&exchange, status, State::Miss, action, COOLDOWN);
                response
            }
            Got::Lost => self.broken(&exchange, Broken::Body),
        }
    }

    /// The answer for the client that caused the fetch.
    fn whole(&self, exchange: &Exchange, whole: &Whole) -> Response {
        let mut response = Response::new(Body::from(whole.body.clone()));
        *response.status_mut() = whole.status;
        *response.headers_mut() = whole.headers.clone();
        set_state(&mut response, State::Miss);
        let action = Action::Allow;
        self.record(exchange, whole.status, State::Miss, action, "allowed");
        response
    }

    fn broken(&self, exchange: &Exchange, why: Broken) -> Response {
        let (status, text) = match why {
            Broken::NoUpstream => (StatusCode::SERVICE_UNAVAILABLE, NO_UPSTREAM),
            Broken::Body | Broken::TooLarge => {
                (StatusCode::BAD_GATEWAY, "bad gateway")
            }
        };
        let mut response = error(status, text);
        set_state(&mut response, State::Miss);
        let action = Action::Allow;
        self.record(exchange, status, State::Miss, action, "allowed");
        response
    }

    /// Answers with something that another request fetched.
    fn give(
        &self,
        exchange: &Exchange,
        found: Found<Cached>,
        with_age: bool,
    ) -> Response {
        let Cached::Http(answer) = found.value else {
            // Its key has the name of another proxy.
            return self.broken(exchange, Broken::Body);
        };
        let mut response = Response::new(Body::from(answer.body.clone()));
        *response.status_mut() = answer.status;
        *response.headers_mut() = answer.headers.clone();
        if with_age || answer.age.is_some() {
            let age = found.age.as_secs() + answer.age.unwrap_or(0);
            response.headers_mut().insert(header::AGE, age.into());
        }
        set_state(&mut response, found.state);
        let action = Action::Allow;
        self.record(exchange, answer.status, found.state, action, "allowed");
        response
    }

    /// Requests with the same key get the same answer.
    fn key(
        &self,
        exchange: &Exchange,
        body: &[u8],
        rule: u64,
        policy: &CachePolicy,
    ) -> Key {
        let more: Vec<&[u8]> = policy
            .key_headers
            .iter()
            .flat_map(|name| {
                exchange
                    .headers
                    .get_all(name)
                    .iter()
                    .map(|v| v.as_bytes())
                    // Keeps the values of two headers apart.
                    .chain([&b"\n"[..]])
            })
            .collect();
        let path = exchange.target.split('?').next();
        self.shared.store.key(
            self.service.name(),
            (
                rule,
                exchange.method.as_str(),
                exchange.host.as_bytes(),
                path,
                exchange.query.sorted(),
                accepted_encodings(&exchange.headers),
                exchange.origin().is_some(),
                more,
                body,
            ),
        )
    }

    fn record(
        &self,
        exchange: &Exchange,
        status: StatusCode,
        cache: State,
        action: Action,
        text: &str,
    ) {
        let upstream = exchange.upstream.as_deref().unwrap_or("");
        let duration = exchange.start.elapsed();
        if self.shared.config.metrics.enable {
            self.durations
                .with_label_values(&[
                    method_label(&exchange.method),
                    status.as_str(),
                    cache.as_str(),
                    action.as_str(),
                    &exchange.rule,
                    upstream,
                ])
                .observe(duration.as_secs_f64());
        }
        info!(
            proxy = self.service.name(),
            path = exchange.path,
            method = exchange.method.as_str(),
            status = status.as_u16(),
            cache = cache.as_str(),
            duration = duration.as_nanos() as u64,
            source = %exchange.source,
            "user-agent" = exchange
                .headers
                .get(header::USER_AGENT)
                .and_then(|v| v.to_str().ok())
                .unwrap_or(""),
            rule_id = &*exchange.rule,
            upstream,
            "request {text}",
        );
    }
}

async fn handle(
    Shares(proxy): Shares<Arc<HttpProxy>>,
    Extension(client): Extension<Client>,
    request: Request,
) -> Response {
    let (mut parts, body) = request.into_parts();
    let id = parts
        .headers
        .get(&REQUEST_ID)
        .filter(|id| {
            let id = id.as_bytes();
            (1..=128).contains(&id.len())
                && !id.iter().any(|b| b.is_ascii_control())
        })
        .cloned()
        .unwrap_or_else(new_id);
    parts.headers.insert(REQUEST_ID, id.clone());
    let origin = parts.headers.get(header::ORIGIN).cloned();
    let shared = proxy.shared.clone();
    let preflight = parts.method == Method::OPTIONS
        && parts
            .headers
            .contains_key(header::ACCESS_CONTROL_REQUEST_METHOD);
    let mut response = proxy.answer(client, parts, body).await;
    let headers = response.headers_mut();
    headers.insert(REQUEST_ID, id);
    if let Some(cors) = shared.cors.as_ref().filter(|_| !preflight) {
        cors.apply(headers, origin.as_ref());
    }
    response
}

fn new_id() -> HeaderValue {
    use std::hash::{BuildHasher, RandomState};
    // Every `RandomState` has other keys, so this is a random number.
    let id = RandomState::new().hash_one(Instant::now());
    HeaderValue::from_str(&format!("{id:016x}"))
        .unwrap_or(HeaderValue::from_static("0"))
}

pub const TOO_LARGE: &str = "request body too large";
pub const NO_UPSTREAM: &str = "no upstream available";
pub const COOLDOWN: &str = "upstream timeout cooldown";

pub fn empty(status: StatusCode) -> Response {
    let mut response = Response::new(Body::empty());
    *response.status_mut() = status;
    response
}

pub fn plain(status: StatusCode, text: impl Into<Body>) -> Response {
    let mut response = Response::new(text.into());
    *response.status_mut() = status;
    response.headers_mut().insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    response
}

/// Like Go's `http.Error`.
pub fn error(status: StatusCode, text: &str) -> Response {
    let mut response = plain(status, format!("{text}\n"));
    response.headers_mut().insert(
        header::X_CONTENT_TYPE_OPTIONS,
        HeaderValue::from_static("nosniff"),
    );
    response
}

pub fn seconds_up(time: Duration) -> u64 {
    time.as_secs() + u64::from(time.subsec_nanos() > 0)
}

pub fn cooldown_headers(headers: &mut HeaderMap, until: Instant) {
    let left = until.saturating_duration_since(Instant::now());
    if !left.is_zero() {
        headers.insert(header::RETRY_AFTER, seconds_up(left).into());
    }
    let no_store = HeaderValue::from_static("no-store");
    headers.insert(header::CACHE_CONTROL, no_store);
}

fn method_label(method: &Method) -> &str {
    match method.as_str() {
        m @ ("CONNECT" | "DELETE" | "GET" | "HEAD" | "OPTIONS" | "PATCH"
        | "POST" | "PUT" | "TRACE") => m,
        _ => "OTHER",
    }
}

/// What of an answer other clients may get, now and later.
fn shareable(
    whole: &Whole,
    policy: &CachePolicy,
    origin: bool,
) -> Option<Put<Cached>> {
    let status = whole.status;
    let wanted = match status {
        StatusCode::OK => true,
        StatusCode::PARTIAL_CONTENT | StatusCode::NOT_MODIFIED => false,
        _ => policy.errors != CachedErrors::None && status.as_u16() < 500,
    };
    if !wanted || !storable(&whole.headers, origin, true) {
        return None;
    }
    let headers = kept(&whole.headers, &policy.preserve_headers);
    let sizes = headers.iter().map(|(n, v)| n.as_str().len() + v.len());
    Some(Put {
        cost: whole.body.len() + 256 + sizes.sum::<usize>(),
        stale: stale_window(&whole.headers, policy.stale),
        value: Cached::Http(Arc::new(HttpAnswer {
            status,
            headers,
            // Not a part of a larger buffer.
            body: Bytes::copy_from_slice(&whole.body),
            age: age(&whole.headers),
        })),
    })
}

type AtEnd = Box<dyn FnOnce(&Whole) + Send>;

/// Passes an answer on while it comes. `end` gets a copy of the whole answer
/// if it fits into memory.
pub fn stream(reply: Reply, end: Option<AtEnd>) -> Response {
    let (answer, busy) = match reply.outcome {
        Outcome::Answer(answer, busy) => (answer, busy),
        Outcome::Failed { .. } => return empty(StatusCode::BAD_GATEWAY),
        Outcome::NoUpstream => {
            return error(StatusCode::SERVICE_UNAVAILABLE, NO_UPSTREAM)
        }
    };
    let (head, body) = answer.into_parts();
    let copy = end.map(|end| Copy {
        status: head.status,
        headers: head.headers.clone(),
        body: Vec::new(),
        end,
    });
    let mut tee = Tee {
        body,
        copy,
        _busy: busy,
    };
    // hyper does not ask an empty body for anything.
    tee.finish();
    Response::from_parts(head, Body::new(tee))
}

/// Copies a body while it goes to the client.
struct Tee {
    body: Incoming,
    copy: Option<Copy>,
    _busy: InFlight,
}

struct Copy {
    status: StatusCode,
    headers: HeaderMap,
    body: Vec<u8>,
    end: AtEnd,
}

impl Tee {
    fn finish(&mut self) {
        if !self.body.is_end_stream() {
            return;
        }
        if let Some(copy) = self.copy.take() {
            (copy.end)(&Whole {
                status: copy.status,
                headers: copy.headers,
                body: copy.body.into(),
            });
        }
    }
}

impl hyper::body::Body for Tee {
    type Data = Bytes;
    type Error = hyper::Error;

    fn poll_frame(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<hyper::Result<Frame<Bytes>>>> {
        let frame = ready!(Pin::new(&mut self.body).poll_frame(cx));
        match &frame {
            Some(Ok(frame)) => {
                let data = frame.data_ref().map_or(&[][..], |d| d);
                if let Some(copy) = &mut self.copy {
                    copy.body.extend_from_slice(data);
                    if copy.body.len() > MAX_ANSWER {
                        self.copy = None;
                    }
                }
            }
            Some(Err(_)) => self.copy = None,
            None => {}
        }
        self.finish();
        Poll::Ready(frame)
    }

    fn is_end_stream(&self) -> bool {
        self.body.is_end_stream()
    }

    fn size_hint(&self) -> SizeHint {
        self.body.size_hint()
    }
}
