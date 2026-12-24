//! Puts the proxies together, and starts, reloads and stops them.

use std::collections::BTreeMap;
use std::io;
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering::Relaxed};
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime};

use axum::body::Body;
use axum::extract::{Request, State};
use axum::response::Response;
use axum::Router;
use hyper::header::{self, HeaderValue};
use hyper::{Method, StatusCode};
use serde_json::json;
use tokio::sync::{mpsc, watch};
use tracing::{error, info, warn};

use crate::config::{unlimited, Action, Config, Service};
use crate::cors::Origins;
use crate::grpc::GrpcProxy;
use crate::http::{error as http_error, plain, HttpProxy, Shared};
use crate::hub::{Dialect, Hub};
use crate::jsonrpc::CallProxy;
use crate::metrics::Metrics;
use crate::rules::{HttpMatch, Rules, Section};
use crate::transport::{listen, serve, Stop, Timeouts};
use crate::upstream::{http_client, Pool, Upstreams};
use crate::ws::{Admission, WsProxy};

/// Load balancers get this long to see that the proxy stops.
const HOLD: Duration = Duration::from_secs(5);
/// From the signal until requests that still run are given up.
const DRAIN: Duration = Duration::from_secs(24);
const WATCH: Duration = Duration::from_millis(500);

pub const VERSION: &str = env!("CARGO_PKG_VERSION");
/// Set by the build.
pub const COMMIT: &str = match option_env!("COSMOGUARD_COMMIT") {
    Some(commit) => commit,
    None => "",
};

/// The EVM WebSocket port has no rules for other requests.
static CLOSED: Section<HttpMatch> = Section {
    default: Action::Deny,
    rules: Vec::new(),
};

pub struct App {
    shared: Arc<Shared>,
    http: Vec<HttpProxy>,
    pools: Vec<Arc<Pool>>,
    grpc: Arc<GrpcProxy>,
    ws: Vec<Arc<WsProxy>>,
    stop: watch::Sender<bool>,
    stopping: Stop,
    done: mpsc::Receiver<()>,
}

impl App {
    pub fn new(config: Config) -> crate::config::Result<Self> {
        let shared =
            Arc::new(Shared::new(config, Metrics::new(), http_client())?);
        let config = &shared.config;
        let (stop, now) = watch::channel(false);
        let (open, done) = mpsc::channel(1);
        let stopping = Stop { now, open };
        let limits = &config.server.websocket_limits;
        let admission = Admission::new(limits.max_connections_per_ip);
        let mut pools = Vec::new();
        let mut pool = |service| {
            let client = shared.client.clone();
            let pool = Pool::new(config, service, &shared.metrics, client)?;
            let pool = Arc::new(pool);
            pools.push(pool.clone());
            Ok::<_, crate::config::Error>(pool)
        };
        let mut ws = Vec::new();
        let mut socket = |name, service, path: &str, dialect, section, count| {
            let targets = config.nodes.iter().map(|n| n.target(service));
            let targets = targets.collect::<Result<Vec<_>, _>>()?;
            let urls = targets.iter().cycle().take(count);
            let hub = Hub::new(
                dialect,
                urls.map(|t| format!("ws://{}{path}", t.authority))
                    .collect(),
                unlimited(limits.max_subscriptions_per_client),
                unlimited(limits.max_subscriptions_per_upstream_connection),
            );
            let proxy = Arc::new(WsProxy::new(
                name,
                shared.clone(),
                hub,
                section,
                Origins::new(&config.server.ws_allowed_origins)
                    .map_err(|e| e.at("server.wsAllowedOrigins"))?,
                admission.clone(),
                stopping.clone(),
            ));
            ws.push(proxy.clone());
            Ok::<_, crate::config::Error>(proxy)
        };
        let http = |service, pool, section| {
            HttpProxy::new(service, shared.clone(), pool, section)
        };
        let calls = |name, pool, section| {
            let shared = shared.clone();
            Some(Arc::new(CallProxy::new(name, shared, pool, section)))
        };

        let lcd = http(Service::Lcd, pool(Service::Lcd)?, |r| &r.lcd);
        let rpc_pool = pool(Service::Rpc)?;
        let mut rpc = http(Service::Rpc, rpc_pool.clone(), |r| &r.rpc);
        rpc.calls = calls("jsonrpc", rpc_pool, |r| &r.jsonrpc);
        if config.rpc.web_socket_enabled {
            let proxy = socket(
                "jsonrpc",
                Service::Rpc,
                "/websocket",
                Dialect::Comet,
                |r: &Rules| &r.jsonrpc,
                config.rpc.web_socket_connections,
            )?;
            rpc.ws = Some(("/websocket", proxy));
        }
        let mut all = vec![lcd, rpc];
        if config.enable_evm {
            let evm_pool = pool(Service::EvmRpc)?;
            let mut evm =
                http(Service::EvmRpc, evm_pool.clone(), |r| &r.evm_http);
            evm.calls = calls("evm_jsonrpc", evm_pool, |r| &r.evm_rpc);
            let mut evm_ws =
                http(Service::EvmRpcWs, pool(Service::EvmRpcWs)?, |_| &CLOSED);
            let proxy = socket(
                "evm_jsonrpc_ws",
                Service::EvmRpcWs,
                "/",
                Dialect::Eth,
                |r: &Rules| &r.evm_ws,
                config.evm.ws.web_socket_connections,
            )?;
            evm_ws.ws = Some(("/", proxy));
            all.extend([evm, evm_ws]);
        }
        Ok(Self {
            grpc: Arc::new(GrpcProxy::new(shared.clone())?),
            http: all,
            pools,
            ws,
            stop,
            stopping,
            done,
            shared,
        })
    }

    /// Finds what is wrong with a config without starting anything.
    pub fn check(config: Config) -> crate::config::Result<()> {
        Self::new(config).map(drop)
    }

    /// Runs until `signal` comes, and then until the requests are done.
    pub async fn run(
        mut self,
        file: PathBuf,
        read: impl Fn(&Path) -> crate::config::Result<Config> + Send + Sync + 'static,
        signal: impl std::future::Future<Output = ()>,
    ) -> io::Result<()> {
        let config = &self.shared.config;
        let address = |port: i64| {
            let host = config.host.trim_matches(['[', ']']);
            let host = host.parse().or_else(|_| match host {
                "localhost" => Ok([127, 0, 0, 1].into()),
                _ => Err(io::Error::other(format!("host {host:?} is no IP"))),
            })?;
            Ok::<_, io::Error>(SocketAddr::new(host, port as u16))
        };
        let open = |port: i64| {
            let address = address(port)?;
            listen(address).map_err(|e| {
                io::Error::new(e.kind(), format!("listen on {address}: {e}"))
            })
        };
        let timeouts = Timeouts::new(&config.server);
        let mut upstreams: Vec<Arc<dyn AsRef<Upstreams> + Send + Sync>> =
            Vec::new();
        for pool in &self.pools {
            pool.upstreams.start_checks(&self.shared.client);
            upstreams.push(pool.clone());
        }
        self.grpc.upstreams.start_checks(&self.shared.client);
        upstreams.push(self.grpc.upstreams.clone());
        let ops = Arc::new(Ops {
            shared: self.shared.clone(),
            upstreams,
            draining: AtomicBool::new(false),
            started: (SystemTime::now(), Instant::now()),
        });
        // All ports are open before the first request is answered.
        let mut servers = Vec::new();
        for proxy in self.http.drain(..) {
            let port = match proxy.service {
                Service::Lcd => config.lcd_port,
                Service::Rpc => config.rpc_port,
                Service::Grpc => config.grpc_port,
                Service::EvmRpc => config.evm_rpc_port,
                Service::EvmRpcWs => config.evm_rpc_ws_port,
            };
            info!(proxy = proxy.service.name(), port, "starting http proxy");
            servers.push((open(port)?, proxy.router(), timeouts));
        }
        let grpc = open(config.grpc_port)?;
        // It answers until the end, so that everyone can see the drain.
        if config.metrics.enable {
            let router = Router::new().fallback(answer).with_state(ops.clone());
            let seconds = Duration::from_secs;
            let timeouts = Timeouts {
                head: seconds(10),
                read: seconds(30),
                write: seconds(30),
                idle: seconds(120),
            };
            let (forever, now) = watch::channel(false);
            let (open_, _) = mpsc::channel(1);
            let listener = open(config.metrics.port)?;
            tokio::spawn(async move {
                serve(listener, router, timeouts, Stop { now, open: open_ })
                    .await;
                drop(forever);
            });
        }
        for ws in &self.ws {
            ws.hub.start();
        }
        for (listener, router, timeouts) in servers {
            let stop = self.stopping.clone();
            tokio::spawn(serve(listener, router, timeouts, stop));
        }
        tokio::spawn(self.grpc.clone().serve(grpc, self.stopping.clone()));
        let ws = std::mem::take(&mut self.ws);
        let watcher = watch_config(file, read, self.shared.clone(), ws);
        let watcher = tokio::spawn(watcher);

        signal.await;
        info!("shutdown signal received, draining");
        ops.draining.store(true, Relaxed);
        tokio::time::sleep(HOLD).await;
        // Nobody listens if nothing was started.
        let _ = self.stop.send(true);
        watcher.abort();
        drop(self.stopping);
        let rest = DRAIN - HOLD;
        // `None` comes when the last connection is gone.
        if tokio::time::timeout(rest, self.done.recv()).await.is_err() {
            warn!("connections were still open at the end of the drain");
        }
        info!("shutdown complete");
        Ok(())
    }
}

/// Applies new rules when the file changes. It looks at the content, since
/// Kubernetes replaces the file through links.
async fn watch_config(
    file: PathBuf,
    read: impl Fn(&Path) -> crate::config::Result<Config>,
    shared: Arc<Shared>,
    ws: Vec<Arc<WsProxy>>,
) {
    let mut current = tokio::fs::read(&file).await.ok();
    let mut before = None;
    loop {
        tokio::time::sleep(WATCH).await;
        let now = tokio::fs::read(&file).await.ok();
        // Twice the same: nobody writes to it right now.
        let settled = now.is_some() && now == before;
        before.clone_from(&now);
        if !settled || now == current {
            continue;
        }
        current = now;
        let outcome = match reload(&read, &file, &shared) {
            Ok(outcome) => {
                for ws in &ws {
                    ws.revoke(&shared.rules()).await;
                }
                outcome
            }
            Err(error) => {
                error!(%error, "config reload failed; keeping the old rules");
                "invalid"
            }
        };
        shared.metrics.reloads.with_label_values(&[outcome]).inc();
        info!(outcome, "config reload");
    }
}

fn reload(
    read: &impl Fn(&Path) -> crate::config::Result<Config>,
    file: &Path,
    shared: &Shared,
) -> crate::config::Result<&'static str> {
    let config = read(file)?;
    if config.without_rules() != shared.config.without_rules() {
        warn!("the config has changes that need a restart; nothing applied");
        return Ok("restart_required");
    }
    shared.set_rules(Rules::new(&config, Some(&shared.rules()))?);
    Ok("applied")
}

/// What the metrics port shows.
struct Ops {
    shared: Arc<Shared>,
    upstreams: Vec<Arc<dyn AsRef<Upstreams> + Send + Sync>>,
    draining: AtomicBool,
    started: (SystemTime, Instant),
}

async fn answer(State(ops): State<Arc<Ops>>, request: Request) -> Response {
    let known = ["/metrics", "/healthz", "/readyz", "/info"];
    let path = request.uri().path();
    if !known.contains(&path) {
        return http_error(StatusCode::NOT_FOUND, "404 page not found");
    }
    if ![Method::GET, Method::HEAD].contains(request.method()) {
        let status = StatusCode::METHOD_NOT_ALLOWED;
        let mut response = http_error(status, "method not allowed");
        let allow = HeaderValue::from_static("GET, HEAD");
        response.headers_mut().insert(header::ALLOW, allow);
        return response;
    }
    match path {
        "/healthz" => plain(StatusCode::OK, "ok"),
        "/readyz" if ops.ready() => plain(StatusCode::OK, "ready"),
        "/readyz" => {
            plain(StatusCode::SERVICE_UNAVAILABLE, "no healthy upstreams")
        }
        "/info" => {
            let mut response = Response::new(Body::from(ops.info()));
            let json = HeaderValue::from_static("application/json");
            response.headers_mut().insert(header::CONTENT_TYPE, json);
            response
        }
        _ => {
            let mut response =
                Response::new(Body::from(ops.shared.metrics.text()));
            let text = HeaderValue::from_static("text/plain; version=0.0.4");
            response.headers_mut().insert(header::CONTENT_TYPE, text);
            response
        }
    }
}

impl Ops {
    fn all(&self) -> impl Iterator<Item = &Upstreams> {
        self.upstreams.iter().map(|u| (**u).as_ref())
    }

    fn ready(&self) -> bool {
        !self.draining.load(Relaxed)
            && self
                .all()
                .all(|pool| pool.all().iter().any(|u| u.healthy()))
    }

    fn info(&self) -> String {
        // A node counts as healthy when all of its services are.
        let mut nodes = BTreeMap::new();
        for upstream in self.all().flat_map(Upstreams::all) {
            *nodes.entry(&upstream.name).or_insert(true) &= upstream.healthy();
        }
        let info = json!({
            "version": VERSION,
            "commit": COMMIT,
            "started_at": rfc3339(self.started.0),
            "uptime_seconds": self.started.1.elapsed().as_secs(),
            "upstreams": {
                "count": nodes.len(),
                "healthy": nodes.values().filter(|ok| **ok).count(),
            },
        });
        format!("{info}\n")
    }
}

fn rfc3339(time: SystemTime) -> String {
    let time = time
        .duration_since(SystemTime::UNIX_EPOCH)
        .unwrap_or_default();
    let seconds = time.as_secs();
    let (mut days, rest) = (seconds / 86_400, seconds % 86_400);
    let mut year = 1970;
    let leap = |y: u64| y % 4 == 0 && (y % 100 != 0 || y % 400 == 0);
    while days >= 365 + u64::from(leap(year)) {
        days -= 365 + u64::from(leap(year));
        year += 1;
    }
    let february = 28 + u64::from(leap(year));
    let lengths = [31, february, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
    let mut month = 0;
    while days >= lengths[month] {
        days -= lengths[month];
        month += 1;
    }
    format!(
        "{year:04}-{:02}-{:02}T{:02}:{:02}:{:02}Z",
        month + 1,
        days + 1,
        rest / 3600,
        rest / 60 % 60,
        rest % 60
    )
}

#[cfg(test)]
#[path = "app_test.rs"]
mod tests;
