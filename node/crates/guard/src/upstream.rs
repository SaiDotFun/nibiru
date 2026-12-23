//! The nodes behind one HTTP proxy: choosing one, health checks, circuit
//! breakers and retries.

use std::future::Future;
use std::net::IpAddr;
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicUsize, Ordering::Relaxed};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use bytes::Bytes;
use http_body_util::{BodyExt, Full, LengthLimitError, Limited};
use hyper::body::Incoming;
use hyper::header::{self, HeaderMap, HeaderName, HeaderValue};
use hyper::{Method, Request, Response, StatusCode, Uri};
use hyper_util::client::legacy::connect::HttpConnector;
use hyper_util::client::legacy::Client;
use hyper_util::rt::{TokioExecutor, TokioTimer};
use prometheus::{IntCounterVec, IntGauge};
use tracing::{info, warn};

use crate::config::{
    CircuitBreaker, Config, Healthcheck, Node, Result, Service, Strategy, Target,
};
use crate::metrics::Metrics;

/// Whether an upstream takes requests. HTTP and gRPC use the same rules.
pub struct Upstream {
    pub name: Arc<str>,
    pub target: Target,
    weight: u32,
    healthy: AtomicBool,
    gauge: IntGauge,
    in_flight: AtomicUsize,
    breaker: Option<(CircuitBreaker, Mutex<Breaker>)>,
    check: Option<(Healthcheck, Uri)>,
}

#[derive(Debug, Default)]
struct Breaker {
    failures: u32,
    state: State,
}

#[derive(Clone, Copy, Debug, Default, PartialEq)]
enum State {
    #[default]
    Closed,
    Open {
        since: Instant,
    },
    /// One request finds out whether the upstream is back.
    Probing,
}

/// Counts a request that an upstream works on, until it is dropped.
pub struct InFlight(Arc<Upstream>);

impl Drop for InFlight {
    fn drop(&mut self) {
        self.0.in_flight.fetch_sub(1, Relaxed);
    }
}

impl Upstream {
    pub fn begin(self: &Arc<Self>) -> InFlight {
        self.in_flight.fetch_add(1, Relaxed);
        InFlight(self.clone())
    }

    pub fn healthy(&self) -> bool {
        self.healthy.load(Relaxed)
    }

    fn set_healthy(&self, healthy: bool) {
        self.healthy.store(healthy, Relaxed);
        self.gauge.set(healthy.into());
    }

    fn state(&self) -> State {
        match &self.breaker {
            Some((_, breaker)) => breaker.lock().unwrap().state,
            None => State::Closed,
        }
    }

    /// Whether the breaker keeps requests away.
    fn open(&self) -> bool {
        match (&self.breaker, self.state()) {
            (_, State::Closed) => false,
            (Some((config, _)), State::Open { since }) => {
                since.elapsed() < config.cooldown_period
            }
            _ => true,
        }
    }

    /// Whether this request may go to the upstream. After the cooldown only
    /// the first one may.
    fn admit(&self) -> bool {
        let Some((config, breaker)) = &self.breaker else {
            return true;
        };
        let mut breaker = breaker.lock().unwrap();
        match breaker.state {
            State::Closed => true,
            State::Open { since }
                if since.elapsed() >= config.cooldown_period =>
            {
                *breaker = Breaker {
                    failures: 0,
                    state: State::Probing,
                };
                true
            }
            _ => false,
        }
    }

    /// Tells the breaker how a request went.
    pub fn record(&self, ok: bool) {
        let Some((config, breaker)) = &self.breaker else {
            return;
        };
        let mut breaker = breaker.lock().unwrap();
        let open = State::Open {
            since: Instant::now(),
        };
        match (breaker.state, ok) {
            (State::Probing, true) => *breaker = Breaker::default(),
            (State::Probing, false) => breaker.state = open,
            (_, true) => breaker.failures = 0,
            (state, false) => {
                breaker.failures += 1;
                if state == State::Closed
                    && breaker.failures >= config.consecutive_failures
                {
                    breaker.state = open;
                }
            }
        }
    }

    /// A request that ended without saying anything about the upstream. If it
    /// was the probe, the next request is.
    pub fn record_neutral(&self) {
        if let Some((config, breaker)) = &self.breaker {
            let mut breaker = breaker.lock().unwrap();
            if breaker.state == State::Probing {
                let ago = Instant::now().checked_sub(config.cooldown_period);
                breaker.state = State::Open {
                    since: ago.unwrap_or_else(Instant::now),
                };
            }
        }
    }

    async fn run_checks(self: Arc<Self>, client: HttpClient) {
        let Some((config, uri)) = &self.check else {
            return;
        };
        let (mut good, mut bad, mut ever) = (0u32, 0u32, false);
        let mut ticks = tokio::time::interval(config.interval);
        ticks.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        loop {
            ticks.tick().await;
            let answer = client.get(uri.clone());
            let ok = tokio::time::timeout(config.timeout, answer)
                .await
                .is_ok_and(|a| a.is_ok_and(|a| a.status().is_success()));
            if ok {
                (good, bad) = (good.saturating_add(1), 0);
                if !self.healthy() && (!ever || good >= config.healthy_after) {
                    ever = true;
                    self.set_healthy(true);
                    info!(upstream = &*self.name, "upstream healthy");
                }
            } else {
                (good, bad) = (0, bad.saturating_add(1));
                if self.healthy() && bad >= config.unhealthy_after {
                    self.set_healthy(false);
                    warn!(upstream = &*self.name, "upstream marked unhealthy");
                }
            }
        }
    }
}

pub type HttpClient = Client<HttpConnector, Full<Bytes>>;

pub fn http_client() -> HttpClient {
    let mut connector = HttpConnector::new();
    connector.set_nodelay(true);
    connector.set_connect_timeout(Some(Duration::from_secs(30)));
    Client::builder(TokioExecutor::new())
        .pool_timer(TokioTimer::new())
        .pool_idle_timeout(Duration::from_secs(90))
        .pool_max_idle_per_host(100)
        .set_host(false)
        .build(connector)
}

/// The upstreams for one service.
pub struct Upstreams {
    /// In the order of the config.
    all: Vec<Arc<Upstream>>,
    strategy: Strategy,
    turn: AtomicU32,
}

impl Upstreams {
    pub fn new(
        config: &Config,
        service: Service,
        metrics: &Metrics,
    ) -> Result<Self> {
        let build = |node: &Node| {
            let check = match node.healthcheck() {
                None => None,
                Some(check) => {
                    let target = node.target(check.service()?)?;
                    let path = check.path.trim_start_matches('/');
                    let uri = format!("http://{}/{path}", target.authority);
                    let uri = uri.parse().map_err(|e| {
                        crate::config::Error::new(format!(
                            "healthcheck.path {path:?}: {e}"
                        ))
                    })?;
                    Some((check.clone(), uri))
                }
            };
            let upstream = Upstream {
                name: node.name.as_str().into(),
                target: node.target(service)?,
                weight: u32::try_from(node.weight).unwrap_or(1).max(1),
                healthy: AtomicBool::new(false),
                gauge: metrics
                    .healthy
                    .with_label_values(&[service.name(), &node.name]),
                in_flight: AtomicUsize::new(0),
                breaker: node
                    .circuit_breaker()
                    .map(|c| (c.clone(), Mutex::default())),
                check,
            };
            // Without a check it is always healthy.
            upstream.set_healthy(upstream.check.is_none());
            Ok(Arc::new(upstream))
        };
        Ok(Self {
            all: config.nodes.iter().map(build).collect::<Result<_>>()?,
            strategy: config.upstream.strategy,
            turn: AtomicU32::new(0),
        })
    }

    pub fn all(&self) -> &[Arc<Upstream>] {
        &self.all
    }

    /// Needs a running Tokio runtime.
    pub fn start_checks(&self, client: &HttpClient) {
        for upstream in self.all.iter().filter(|u| u.check.is_some()) {
            tokio::spawn(upstream.clone().run_checks(client.clone()));
        }
    }

    /// Chooses an upstream that is not in `tried`. When none is healthy, any
    /// of them is better than no answer.
    pub fn pick(&self, tried: &[Arc<Upstream>]) -> Option<Arc<Upstream>> {
        if let ([only], []) = (&*self.all, tried) {
            return Some(only.clone());
        }
        let new = |u: &&Arc<Upstream>| !tried.iter().any(|t| Arc::ptr_eq(t, u));
        let usable = |u: &&Arc<Upstream>| u.healthy() && !u.open();
        let mut set: Vec<_> = self.all.iter().filter(usable).collect();
        if set.is_empty() {
            set = self.all.iter().collect();
        }
        set.retain(new);
        if set.is_empty() {
            return self.all.iter().find(new).cloned();
        }
        let picked = self.choose(&set);
        if !picked.admit() {
            // Another request probes it already.
            let other = set.iter().find(|u| u.state() == State::Closed);
            return Some((*other.unwrap_or(&picked)).clone());
        }
        Some(picked.clone())
    }

    fn choose<'a>(&self, set: &[&'a Arc<Upstream>]) -> &'a Arc<Upstream> {
        let turn = |n: u32| self.turn.fetch_add(1, Relaxed) % n;
        let in_turn =
            |set: &[&'a Arc<Upstream>]| set[turn(set.len() as u32) as usize];
        match self.strategy {
            Strategy::PrimaryFailover => set[0],
            Strategy::RoundRobin => in_turn(set),
            Strategy::LeastConn => {
                let load = |u: &Arc<Upstream>| u.in_flight.load(Relaxed);
                let loads: Vec<_> = set.iter().map(|u| load(u)).collect();
                let least = loads.iter().min().copied().unwrap_or(0);
                let tied: Vec<_> = set
                    .iter()
                    .zip(&loads)
                    .filter(|(_, load)| **load == least)
                    .map(|(u, _)| *u)
                    .collect();
                in_turn(&tied)
            }
            Strategy::WeightedRoundRobin => {
                let total: u32 = set
                    .iter()
                    .fold(0, |sum: u32, u| sum.saturating_add(u.weight));
                let mut at = turn(total);
                for upstream in set {
                    if at < upstream.weight {
                        return upstream;
                    }
                    at -= upstream.weight;
                }
                set[0]
            }
        }
    }
}

/// A request as the client sent it, ready to go to any upstream.
#[derive(Clone)]
pub struct Forward {
    pub method: Method,
    /// Path and query.
    pub target: String,
    pub host: HeaderValue,
    /// Without those that concern only the client's connection.
    pub headers: HeaderMap,
    pub body: Bytes,
}

/// How a request to the upstreams ended.
pub struct Reply {
    /// The last one that was asked.
    pub upstream: Option<Arc<str>>,
    pub outcome: Outcome,
}

pub enum Outcome {
    Answer(Response<Incoming>, InFlight),
    /// No connection, or no answer in the time that the config allows.
    Failed {
        timed_out: bool,
    },
    /// There is nothing to ask.
    NoUpstream,
}

impl AsRef<Upstreams> for Upstreams {
    fn as_ref(&self) -> &Upstreams {
        self
    }
}

impl AsRef<Upstreams> for Pool {
    fn as_ref(&self) -> &Upstreams {
        &self.upstreams
    }
}

pub struct Pool {
    service: Service,
    pub upstreams: Upstreams,
    client: HttpClient,
    requests: IntCounterVec,
    retries: usize,
    /// The longest wait for the headers of the answer.
    patience: Option<Duration>,
}

impl Pool {
    pub fn new(
        config: &Config,
        service: Service,
        metrics: &Metrics,
        client: HttpClient,
    ) -> Result<Self> {
        let wait = config.server.write_timeout;
        Ok(Self {
            service,
            upstreams: Upstreams::new(config, service, metrics)?,
            client,
            requests: metrics.upstream_requests.clone(),
            retries: usize::try_from(config.upstream.retries.max).unwrap_or(0),
            patience: (!wait.is_zero()).then_some(wait),
        })
    }

    /// Tries more upstreams only when it is safe to send the request twice.
    pub async fn send(
        &self,
        forward: &Forward,
        rule: &str,
        deadline: Option<Instant>,
    ) -> Reply {
        let safe = [Method::GET, Method::HEAD, Method::OPTIONS]
            .contains(&forward.method);
        let attempts = if safe { self.retries + 1 } else { 1 };
        let patience = self.patience.map(|p| Instant::now() + p);
        let deadline = deadline.into_iter().chain(patience).min();
        let mut tried: Vec<Arc<Upstream>> = Vec::new();
        let mut timed_out = false;
        let mut outcome = None;
        while tried.len() < attempts.min(self.upstreams.all.len()) && !timed_out
        {
            let Some(upstream) = self.upstreams.pick(&tried) else {
                break;
            };
            let busy = upstream.begin();
            let answer = self.client.request(forward.to(&upstream.target));
            let answer = match before(deadline, answer).await {
                Some(answer) => answer.ok(),
                None => {
                    timed_out = true;
                    None
                }
            };
            upstream.record(
                answer.as_ref().is_some_and(|a| {
                    !(502..=504).contains(&a.status().as_u16())
                }),
            );
            tried.push(upstream);
            if let Some(mut answer) = answer {
                strip_connection_headers(answer.headers_mut());
                outcome = Some(Outcome::Answer(answer, busy));
                break;
            }
        }
        let upstream = tried.last().map(|u| u.name.clone());
        if let Some(name) = &upstream {
            self.requests
                .with_label_values(&[self.service.name(), name, rule])
                .inc();
        }
        Reply {
            outcome: outcome.unwrap_or(match upstream {
                Some(_) => Outcome::Failed { timed_out },
                None => Outcome::NoUpstream,
            }),
            upstream,
        }
    }

    /// Like `send`, and reads the whole answer.
    pub async fn fetch(
        &self,
        forward: &Forward,
        rule: &str,
        limit: Duration,
    ) -> Fetched {
        let deadline = Instant::now().checked_add(limit);
        let Reply { upstream, outcome } =
            self.send(forward, rule, deadline).await;
        let (mut timed_out, answer) = match outcome {
            Outcome::Failed { timed_out } => {
                let whole = Whole {
                    status: StatusCode::BAD_GATEWAY,
                    headers: HeaderMap::new(),
                    body: Bytes::new(),
                };
                (timed_out, Ok(whole))
            }
            Outcome::NoUpstream => (false, Err(Broken::NoUpstream)),
            Outcome::Answer(answer, _busy) => {
                let (head, body) = answer.into_parts();
                let body = Limited::new(body, MAX_ANSWER).collect();
                match before(deadline, body).await {
                    Some(Ok(body)) => {
                        let whole = Whole {
                            status: head.status,
                            headers: head.headers,
                            body: body.to_bytes(),
                        };
                        (false, Ok(whole))
                    }
                    Some(Err(e)) if e.is::<LengthLimitError>() => {
                        (false, Err(Broken::TooLarge))
                    }
                    Some(Err(_)) => (false, Err(Broken::Body)),
                    None => (true, Err(Broken::Body)),
                }
            }
        };
        timed_out |= answer
            .as_ref()
            .is_ok_and(|w| w.status == StatusCode::GATEWAY_TIMEOUT);
        Fetched {
            upstream,
            timed_out,
            answer,
        }
    }
}

/// The largest answer that is held in memory.
pub const MAX_ANSWER: usize = 32 << 20;

pub struct Fetched {
    pub upstream: Option<Arc<str>>,
    /// The upstream took too long, or says that something behind it did.
    pub timed_out: bool,
    pub answer: std::result::Result<Whole, Broken>,
}

/// An answer that is completely here.
pub struct Whole {
    pub status: StatusCode,
    pub headers: HeaderMap,
    pub body: Bytes,
}

/// Why there is no answer to pass on.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Broken {
    TooLarge,
    /// The connection ended in the middle.
    Body,
    NoUpstream,
}

/// `None` when the deadline comes first.
async fn before<F: Future>(
    deadline: Option<Instant>,
    work: F,
) -> Option<F::Output> {
    match deadline {
        Some(at) => tokio::time::timeout_at(at.into(), work).await.ok(),
        None => Some(work.await),
    }
}

const CONNECTION_HEADERS: [HeaderName; 9] = [
    header::CONNECTION,
    HeaderName::from_static("proxy-connection"),
    HeaderName::from_static("keep-alive"),
    header::PROXY_AUTHENTICATE,
    header::PROXY_AUTHORIZATION,
    header::TE,
    header::TRAILER,
    header::TRANSFER_ENCODING,
    header::UPGRADE,
];

/// Whether a header is about one connection and not about the answer.
pub fn is_connection_header(name: &HeaderName) -> bool {
    CONNECTION_HEADERS.contains(name)
}

fn strip_connection_headers(headers: &mut HeaderMap) {
    let named: Vec<HeaderName> = headers
        .get_all(header::CONNECTION)
        .iter()
        .flat_map(|v| v.to_str().unwrap_or("").split(','))
        .filter_map(|name| name.trim().parse().ok())
        .collect();
    for name in named.iter().chain(&CONNECTION_HEADERS) {
        headers.remove(name);
    }
}

impl Forward {
    pub fn new(
        method: Method,
        target: String,
        host: HeaderValue,
        mut headers: HeaderMap,
        client: IpAddr,
    ) -> Self {
        let trailers = headers
            .get_all(header::TE)
            .iter()
            .flat_map(|v| v.to_str().unwrap_or("").split(','))
            .any(|v| v.trim().eq_ignore_ascii_case("trailers"));
        strip_connection_headers(&mut headers);
        // The body is here already, with a length.
        for name in [header::EXPECT, header::CONTENT_LENGTH, header::HOST] {
            headers.remove(name);
        }
        if trailers {
            headers.insert(header::TE, HeaderValue::from_static("trailers"));
        }
        let hops: Vec<&[u8]> = headers
            .get_all("x-forwarded-for")
            .iter()
            .map(|v| v.as_bytes())
            .collect();
        let client = client.to_string();
        let mut hops = hops.join(&b", "[..]);
        if !hops.is_empty() {
            hops.extend(b", ");
        }
        hops.extend(client.as_bytes());
        if let Ok(hops) = HeaderValue::from_bytes(&hops) {
            headers.insert("x-forwarded-for", hops);
        }
        if !host.is_empty() {
            headers.insert("x-forwarded-host", host.clone());
        }
        headers.insert("x-forwarded-proto", HeaderValue::from_static("http"));
        Self {
            method,
            target,
            host,
            headers,
            body: Bytes::new(),
        }
    }

    fn to(&self, target: &Target) -> Request<Full<Bytes>> {
        let mut request = Request::new(Full::new(self.body.clone()));
        *request.method_mut() = self.method.clone();
        *request.headers_mut() = self.headers.clone();
        let host = match target.own_host {
            true => {
                let name = &target.authority;
                HeaderValue::from_str(name.strip_suffix(":80").unwrap_or(name))
                    .unwrap_or_else(|_| self.host.clone())
            }
            false => self.host.clone(),
        };
        request.headers_mut().insert(header::HOST, host);
        // `*` is the target of an `OPTIONS` request about the whole server.
        let path = match self.target.as_str() {
            "*" => "/",
            path => path,
        };
        // Both parts were read from valid URIs.
        *request.uri_mut() = format!("http://{}{path}", target.authority)
            .parse()
            .unwrap_or_default();
        request
    }
}

#[cfg(test)]
#[path = "upstream_test.rs"]
mod tests;
