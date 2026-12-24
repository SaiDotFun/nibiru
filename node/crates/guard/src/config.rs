//! The config file of CosmoGuard, read as strictly as the Go proxy reads it.

use std::collections::BTreeMap;
use std::fmt;
use std::time::Duration;

use serde::de::{self, Deserializer};
use serde::Deserialize;
use serde_yaml::Value;

use crate::env::{self, Lookup};
use crate::rules::{Cidr, Rules};

#[derive(Debug, thiserror::Error)]
#[error("{0}")]
pub struct Error(String);

impl Error {
    pub fn new(text: impl Into<String>) -> Self {
        Self(text.into())
    }

    /// Says where in the config the problem is.
    pub fn at(self, place: impl fmt::Display) -> Self {
        Self(format!("{place}: {}", self.0))
    }
}

pub type Result<T> = std::result::Result<T, Error>;

/// Everything except `node`, which `parse` moves into `nodes`.
#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct Config {
    pub host: String,
    pub rpc_port: i64,
    pub lcd_port: i64,
    pub grpc_port: i64,
    pub enable_evm: bool,
    pub evm_rpc_port: i64,
    pub evm_rpc_ws_port: i64,
    node: Option<Node>,
    pub nodes: Vec<Node>,
    pub upstream: Upstream,
    pub cache: Cache,
    pub server: Server,
    auth: Option<Value>,
    pub cors: Cors,
    pub lcd: HttpSection,
    pub rpc: RpcSection,
    pub grpc: GrpcSection,
    pub evm: Evm,
    pub metrics: Metrics,
    dashboard: Option<Value>,
    tracing: Option<Value>,
    #[serde(skip)]
    pub(crate) dashboard_enabled: bool,
    #[serde(skip)]
    pub(crate) cluster_enabled: bool,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct Node {
    pub name: String,
    pub host: String,
    pub rpc_port: i64,
    pub lcd_port: i64,
    pub grpc_port: i64,
    pub evm_rpc_port: i64,
    pub evm_rpc_ws_port: i64,
    pub tls: bool,
    #[serde(rename = "rpcURL")]
    pub rpc_url: String,
    #[serde(rename = "lcdURL")]
    pub lcd_url: String,
    #[serde(rename = "grpcURL")]
    pub grpc_url: String,
    #[serde(rename = "evmRpcURL")]
    pub evm_rpc_url: String,
    #[serde(rename = "evmRpcWsURL")]
    pub evm_rpc_ws_url: String,
    pub weight: i64,
    pub healthcheck: Option<Healthcheck>,
    pub circuit_breaker: Option<CircuitBreaker>,
    pub(crate) discovery: Option<Value>,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct Healthcheck {
    enable: Option<bool>,
    pub path: String,
    pub service: String,
    #[serde(deserialize_with = "duration")]
    pub interval: Duration,
    #[serde(deserialize_with = "duration")]
    pub timeout: Duration,
    pub unhealthy_after: u32,
    pub healthy_after: u32,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct CircuitBreaker {
    enable: Option<bool>,
    pub consecutive_failures: u32,
    #[serde(deserialize_with = "duration")]
    pub cooldown_period: Duration,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct Upstream {
    pub strategy: Strategy,
    pub retries: Retries,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum Strategy {
    #[default]
    #[serde(alias = "")]
    WeightedRoundRobin,
    RoundRobin,
    LeastConn,
    PrimaryFailover,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct Retries {
    pub max: i64,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct Cache {
    #[serde(deserialize_with = "duration")]
    pub ttl: Duration,
    /// Separates the clusters that share one store, so it has no effect here.
    key: String,
    pub coalesce: Option<bool>,
    #[serde(deserialize_with = "duration")]
    pub stale_while_revalidate: Duration,
    #[serde(deserialize_with = "duration")]
    pub http_foreground_fetch_timeout: Duration,
    #[serde(deserialize_with = "duration")]
    pub grpc_foreground_fetch_timeout: Duration,
    pub memory: CacheMemory,
    cluster: Option<Value>,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct CacheMemory {
    /// 0 means no limit.
    pub max_bytes: Option<u64>,
    /// 0 means no limit.
    pub max_items: u64,
    distributed_max_bytes_per_node: Option<u64>,
    pub reserve_fraction: Option<f64>,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct Server {
    #[serde(deserialize_with = "duration")]
    pub read_header_timeout: Duration,
    #[serde(deserialize_with = "duration")]
    pub read_timeout: Duration,
    /// Zero means no limit.
    #[serde(deserialize_with = "duration")]
    pub write_timeout: Duration,
    #[serde(deserialize_with = "duration")]
    pub idle_timeout: Duration,
    max_request_body: Option<usize>,
    ws_read_limit: Option<usize>,
    pub ws_allowed_origins: Vec<String>,
    pub websocket_limits: WebSocketLimits,
    pub trusted_proxies: Vec<String>,
}

impl Server {
    pub fn max_request_body(&self) -> usize {
        unlimited(self.max_request_body.unwrap_or(5 << 20))
    }

    pub fn ws_read_limit(&self) -> usize {
        unlimited(self.ws_read_limit.unwrap_or(1 << 20))
    }

    pub fn trusted_proxies(&self) -> Result<Vec<Cidr>> {
        self.trusted_proxies
            .iter()
            .map(|c| c.trim())
            .filter(|c| !c.is_empty())
            .map(|c| c.parse())
            .collect::<Result<_>>()
            .map_err(|e| e.at("trustedProxies"))
    }
}

/// Limits of 0 are no limits.
#[derive(Clone, Debug, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct WebSocketLimits {
    pub max_subscriptions_per_client: usize,
    /// Without authentication, clients have no identity to count by.
    max_subscriptions_per_identity: usize,
    pub max_subscriptions_per_upstream_connection: usize,
    #[serde(rename = "maxConnectionsPerIP")]
    pub max_connections_per_ip: usize,
}

impl Default for WebSocketLimits {
    fn default() -> Self {
        Self {
            max_subscriptions_per_client: 32,
            max_subscriptions_per_identity: 128,
            max_subscriptions_per_upstream_connection: 10,
            max_connections_per_ip: 16,
        }
    }
}

/// Turns the 0 that stands for "no limit" into the largest number.
pub fn unlimited(limit: usize) -> usize {
    match limit {
        0 => usize::MAX,
        n => n,
    }
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct Cors {
    pub enable: bool,
    pub allowed_origins: Vec<String>,
    pub allowed_methods: Vec<String>,
    pub allowed_headers: Vec<String>,
    pub expose_headers: Vec<String>,
    #[serde(deserialize_with = "duration")]
    pub max_age: Duration,
    pub credentials: bool,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Action {
    Allow,
    #[default]
    #[serde(alias = "")]
    Deny,
}

impl Action {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Allow => "allow",
            Self::Deny => "deny",
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct HttpSection {
    pub default: Action,
    pub rules: Vec<HttpRule>,
}

#[derive(Clone, Debug, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct RpcSection {
    pub default: Action,
    pub rules: Vec<HttpRule>,
    pub jsonrpc: JsonRpcSection,
    pub web_socket_enabled: bool,
    pub web_socket_connections: usize,
}

impl Default for RpcSection {
    fn default() -> Self {
        Self {
            default: Action::Deny,
            rules: Vec::new(),
            jsonrpc: JsonRpcSection::default(),
            web_socket_enabled: true,
            web_socket_connections: 0,
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct JsonRpcSection {
    pub default: Action,
    pub rules: Vec<JsonRpcRule>,
    max_batch_size: Option<i64>,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct GrpcSection {
    pub default: Action,
    pub rules: Vec<GrpcRule>,
    protosets: Vec<String>,
    pub max_recv_msg_size: usize,
    pub max_send_msg_size: usize,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct Evm {
    pub rpc: EvmRpc,
    pub ws: EvmWs,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct EvmRpc {
    pub default: Action,
    pub rules: Vec<JsonRpcRule>,
    pub http_rules: Vec<HttpRule>,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct EvmWs {
    pub default: Action,
    pub rules: Vec<JsonRpcRule>,
    pub web_socket_connections: usize,
}

#[derive(Clone, Debug, PartialEq, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct Metrics {
    pub enable: bool,
    pub port: i64,
    #[serde(rename = "webUI")]
    web_ui: Option<Value>,
}

impl Default for Metrics {
    fn default() -> Self {
        Self {
            enable: true,
            port: 0,
            web_ui: None,
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct HttpRule {
    pub priority: i64,
    #[serde(deserialize_with = "present")]
    pub action: Option<Action>,
    pub tag: String,
    #[serde(rename = "match")]
    pub matches: Option<Match>,
    pub paths: Vec<String>,
    pub methods: Vec<String>,
    #[serde(deserialize_with = "texts")]
    pub query: BTreeMap<String, String>,
    pub cache: Option<RuleCache>,
    pub rate_limit: Option<RateLimit>,
    pub auth: Option<RuleAuth>,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct Match {
    pub all: Vec<Match>,
    pub any: Vec<Match>,
    pub none: Vec<Match>,
    pub method: String,
    pub methods: Vec<String>,
    pub path: String,
    pub paths: Vec<String>,
    #[serde(deserialize_with = "texts")]
    pub query: BTreeMap<String, String>,
    #[serde(deserialize_with = "texts")]
    pub header: BTreeMap<String, String>,
    #[serde(rename = "sourceIP")]
    pub source_ip: String,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct JsonRpcRule {
    pub priority: i64,
    #[serde(deserialize_with = "present")]
    pub action: Option<Action>,
    pub tag: String,
    pub methods: Vec<String>,
    pub params: Value,
    pub cache: Option<RuleCache>,
    pub auth: Option<RuleAuth>,
    pub rate_limit: Option<RateLimit>,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct GrpcRule {
    pub priority: i64,
    #[serde(deserialize_with = "present")]
    pub action: Option<Action>,
    pub tag: String,
    pub methods: Vec<String>,
    pub cache: Option<RuleCache>,
    pub auth: Option<RuleAuth>,
    pub rate_limit: Option<RateLimit>,
}

/// Has no effect while `auth` is off, except on the ID of the rule.
#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub struct RuleAuth {
    pub require: Option<bool>,
    pub scopes: Vec<String>,
    pub identities: Vec<String>,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(default, rename_all = "camelCase", deny_unknown_fields)]
pub struct RuleCache {
    pub enable: bool,
    #[serde(deserialize_with = "duration")]
    pub ttl: Duration,
    pub cache_error: bool,
    pub cache_error_class: String,
    #[serde(deserialize_with = "duration")]
    pub timeout_cooldown: Duration,
    pub cache_empty_result: bool,
    pub coalesce: Option<bool>,
    #[serde(deserialize_with = "duration")]
    pub stale_while_revalidate: Duration,
    pub disable_stale_while_revalidate: bool,
    pub preserve_headers: Vec<String>,
    pub key_mode: String,
    pub key_metadata: Option<Vec<String>>,
}

#[derive(Clone, Debug, PartialEq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct RateLimit {
    #[serde(deserialize_with = "rate")]
    pub rate: f64,
    #[serde(default)]
    pub burst: u32,
    #[serde(default)]
    pub scope: Scope,
    /// Only a shared store can fail, and there is none.
    #[serde(default)]
    failure_mode: Option<FailureMode>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "kebab-case")]
enum FailureMode {
    FailOpen,
    FailClosed,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum Scope {
    Global,
    #[default]
    #[serde(rename = "per-ip", alias = "")]
    PerIp,
    PerIdentity,
    Compound,
}

impl Scope {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Global => "global",
            Self::PerIp => "per-ip",
            Self::PerIdentity => "per-identity",
            Self::Compound => "compound",
        }
    }
}

impl Config {
    pub fn read(path: &std::path::Path) -> Result<Self> {
        let raw = std::fs::read_to_string(path).map_err(|e| {
            Error::new(format!("error reading config file: {e}"))
        })?;
        Self::parse(&raw, &|name| std::env::var(name).ok())
    }

    pub fn parse(raw: &str, env: Lookup) -> Result<Self> {
        let text = env::interpolate(raw, env)?;
        let mut documents = serde_yaml::Deserializer::from_str(&text);
        let mut value = match documents.next() {
            Some(document) => Value::deserialize(document).map_err(yaml)?,
            None => Value::Null,
        };
        if documents.next().is_some() {
            return Err(Error::new(
                "config file must contain only one YAML document",
            ));
        }
        value.apply_merge().map_err(yaml)?;
        drop_nulls(&mut value);
        if let Some(cache) = value.get("cache") {
            for key in ["backend", "redis", "redis-sentinel"] {
                if cache.get(key).is_some() {
                    return Err(Error::new(format!(
                        "cache.{key} was removed in CosmoGuard v4. Remove it"
                    )));
                }
            }
        }
        let mut config: Self = match value {
            Value::Null => Self::default(),
            value => serde_path_to_error::deserialize(value).map_err(|e| {
                let place = e.path().to_string();
                Error::new(format!(
                    "error in config file: {place}: {}",
                    e.into_inner()
                ))
            })?,
        };
        config.finish(env)?;
        Ok(config)
    }

    /// What takes effect without a restart is left out, so two configs that
    /// are equal here can replace each other in a running proxy.
    pub fn without_rules(&self) -> Self {
        let mut fixed = self.clone();
        fixed.lcd = HttpSection::default();
        fixed.rpc.default = Action::Deny;
        fixed.rpc.rules.clear();
        fixed.rpc.jsonrpc = JsonRpcSection::default();
        fixed.grpc.default = Action::Deny;
        fixed.grpc.rules.clear();
        fixed.evm.rpc = EvmRpc::default();
        fixed.evm.ws.default = Action::Deny;
        fixed.evm.ws.rules.clear();
        fixed.server.trusted_proxies.clear();
        fixed
    }

    /// The most calls in a batch.
    pub fn max_batch(&self) -> usize {
        match self.rpc.jsonrpc.max_batch_size {
            None => 100,
            Some(n) => usize::try_from(n).map_or(usize::MAX, unlimited),
        }
    }

    fn finish(&mut self, env: Lookup) -> Result<()> {
        let node = self.node.take().unwrap_or_default();
        if self.nodes.is_empty() {
            self.nodes.push(node);
        } else if node != Node::default() {
            return Err(Error::new(
                "config: set either `node:` (v3) or `nodes:` (v4), not both",
            ));
        }
        self.fill_defaults();
        self.dashboard_enabled = enabled(&self.dashboard);
        self.cluster_enabled = self.cache.cluster.is_some();
        env::apply_overrides(self, env)?;
        for (i, node) in self.nodes.iter_mut().enumerate() {
            fill(&mut node.name, format!("node-{i}"));
            let place = format!("nodes[{i}] ({})", node.name);
            node.check().map_err(|e| e.at(place))?;
        }
        self.refuse_unsupported()?;
        self.check()?;
        // Fails here instead of when the proxy starts.
        Rules::new(self, None)?;
        crate::cors::CorsPolicy::new(&self.cors)?;
        self.server.trusted_proxies()?;
        Ok(())
    }

    /// As in Go, a zero in the file also means the default.
    fn fill_defaults(&mut self) {
        let seconds = Duration::from_secs;
        fill(&mut self.host, "0.0.0.0".into());
        fill(&mut self.rpc_port, 16657);
        fill(&mut self.lcd_port, 11317);
        fill(&mut self.grpc_port, 19090);
        fill(&mut self.evm_rpc_port, 18545);
        fill(&mut self.evm_rpc_ws_port, 18546);
        for node in &mut self.nodes {
            fill(&mut node.host, "127.0.0.1".into());
            fill(&mut node.rpc_port, 26657);
            fill(&mut node.lcd_port, 1317);
            fill(&mut node.grpc_port, 9090);
            fill(&mut node.evm_rpc_port, 8545);
            fill(&mut node.evm_rpc_ws_port, 8546);
            fill(&mut node.weight, 1);
            if let Some(check) = &mut node.healthcheck {
                fill(&mut check.path, "/status".into());
                fill(&mut check.service, "rpc".into());
                fill(&mut check.interval, seconds(5));
                fill(&mut check.timeout, seconds(2));
                fill(&mut check.unhealthy_after, 3);
                fill(&mut check.healthy_after, 2);
            }
            if let Some(breaker) = &mut node.circuit_breaker {
                fill(&mut breaker.consecutive_failures, 5);
                fill(&mut breaker.cooldown_period, seconds(30));
            }
        }
        fill(&mut self.upstream.retries.max, 2);
        fill(&mut self.cache.ttl, seconds(5));
        fill(&mut self.cache.http_foreground_fetch_timeout, seconds(300));
        fill(&mut self.cache.grpc_foreground_fetch_timeout, seconds(300));
        fill(&mut self.server.read_header_timeout, seconds(10));
        fill(&mut self.server.read_timeout, seconds(30));
        fill(&mut self.server.idle_timeout, seconds(60));
        fill(&mut self.rpc.web_socket_connections, 40);
        fill(&mut self.evm.ws.web_socket_connections, 40);
        fill(&mut self.grpc.max_recv_msg_size, 10 << 20);
        fill(&mut self.grpc.max_send_msg_size, i32::MAX as usize);
        fill(&mut self.metrics.port, 9001);
        let http = [&mut self.lcd.rules, &mut self.rpc.rules];
        for rule in http
            .into_iter()
            .flatten()
            .chain(&mut self.evm.rpc.http_rules)
        {
            fill(&mut rule.priority, 1000);
        }
        let calls = [&mut self.rpc.jsonrpc.rules, &mut self.evm.rpc.rules];
        for rule in calls.into_iter().flatten().chain(&mut self.evm.ws.rules) {
            fill(&mut rule.priority, 1000);
        }
        for rule in &mut self.grpc.rules {
            fill(&mut rule.priority, 1000);
        }
    }

    /// These parts of the Go proxy have no Rust version. Starting without
    /// them would leave out something that the operator relies on.
    fn refuse_unsupported(&self) -> Result<()> {
        let node = |f: fn(&Node) -> bool| self.nodes.iter().any(f);
        let found = [
            ("auth.enable", enabled(&self.auth)),
            ("cache.cluster", self.cluster_enabled),
            ("dashboard.enable", self.dashboard_enabled),
            ("grpc.protosets", !self.grpc.protosets.is_empty()),
            ("metrics.webUI.enable", enabled(&self.metrics.web_ui)),
            ("nodes[].discovery", node(|n| n.discovery.is_some())),
            ("nodes[].tls", node(|n| n.tls)),
            ("tracing.enable", enabled(&self.tracing)),
        ];
        match found.iter().find(|(_, used)| *used) {
            Some((key, _)) => Err(Error::new(format!(
                "{key} is not supported by the Rust version of CosmoGuard"
            ))),
            None => Ok(()),
        }
    }

    fn check(&self) -> Result<()> {
        if self.cors.enable
            && self.cors.credentials
            && self.cors.allowed_origins.iter().any(|o| o == "*")
        {
            return Err(Error::new(
                "cors: credentials=true is incompatible with \
                 allowedOrigins=\"*\"; specify explicit origins (or origin \
                 globs)",
            ));
        }
        if let Some(f) = self.cache.memory.reserve_fraction {
            if !(0.0..0.9).contains(&f) {
                return Err(Error::new(format!(
                    "cache.memory.reserveFraction must be a finite value in \
                     [0, 0.9); got {f}"
                )));
            }
        }
        let mut ports = vec![
            ("rpcPort", self.rpc_port),
            ("lcdPort", self.lcd_port),
            ("grpcPort", self.grpc_port),
        ];
        if self.enable_evm {
            ports.push(("evmRpcPort", self.evm_rpc_port));
            ports.push(("evmRpcWsPort", self.evm_rpc_ws_port));
        }
        if self.metrics.enable {
            ports.push(("metrics.port", self.metrics.port));
        }
        let mut seen = BTreeMap::new();
        for (field, port) in ports {
            if !(1..=65535).contains(&port) {
                return Err(Error::new(format!(
                    "{field}: port {port} out of range (want 1..65535)"
                )));
            }
            if let Some(other) = seen.insert(port, field) {
                return Err(Error::new(format!(
                    "listener port collision: {other} and {field} both bind \
                     port {port}"
                )));
            }
        }
        Ok(())
    }
}

/// The parts of a node that CosmoGuard stands in front of.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Service {
    Lcd,
    Rpc,
    Grpc,
    EvmRpc,
    EvmRpcWs,
}

impl Service {
    /// The name in metrics.
    pub fn name(self) -> &'static str {
        match self {
            Self::Lcd => "lcd",
            Self::Rpc => "rpc",
            Self::Grpc => "grpc",
            Self::EvmRpc => "evm_rpc",
            Self::EvmRpcWs => "evm_rpc_ws",
        }
    }

    fn named(name: &str) -> Option<Self> {
        [Self::Lcd, Self::Rpc, Self::EvmRpc, Self::EvmRpcWs]
            .into_iter()
            .find(|s| s.name() == name)
    }
}

/// Where a service of a node listens.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Target {
    /// Host and port, as in a URL.
    pub authority: String,
    /// Whether the config gives a URL. The upstream then gets its own name as
    /// the `Host` instead of the one that the client sent.
    pub own_host: bool,
}

impl Node {
    pub fn target(&self, service: Service) -> Result<Target> {
        let (field, url, port, schemes): (_, _, _, &[&str]) = match service {
            Service::Lcd => ("lcdURL", &self.lcd_url, self.lcd_port, &["http"]),
            Service::Rpc => ("rpcURL", &self.rpc_url, self.rpc_port, &["http"]),
            Service::Grpc => {
                ("grpcURL", &self.grpc_url, self.grpc_port, &["grpc", "http"])
            }
            Service::EvmRpc => {
                ("evmRpcURL", &self.evm_rpc_url, self.evm_rpc_port, &["http"])
            }
            Service::EvmRpcWs => (
                "evmRpcWsURL",
                &self.evm_rpc_ws_url,
                self.evm_rpc_ws_port,
                &["http", "ws"],
            ),
        };
        if url.is_empty() {
            let host = match self.host.contains(':') {
                true => format!("[{}]", self.host),
                false => self.host.clone(),
            };
            let authority = format!("{host}:{port}");
            authority
                .parse::<hyper::http::uri::Authority>()
                .map_err(|e| Error::new(format!("host {host:?}: {e}")))?;
            return Ok(Target {
                authority,
                own_host: false,
            });
        }
        let bad = |why: &str| Error::new(format!("{field}: URL {url:?} {why}"));
        let uri: hyper::Uri = url.parse().map_err(|_| bad("is not valid"))?;
        let scheme = uri.scheme_str().unwrap_or("").to_lowercase();
        if !schemes.contains(&scheme.as_str()) {
            return Err(bad(&format!(
                "has an unsupported scheme (want one of {schemes:?}; there is \
                 no TLS to upstreams)"
            )));
        }
        let authority = uri.authority().ok_or_else(|| bad("missing host"))?;
        if authority.as_str().contains('@') {
            return Err(bad("must not include userinfo"));
        }
        Ok(Target {
            authority: match authority.port_u16() {
                Some(80) | None => format!("{}:80", authority.host()),
                Some(_) => authority.to_string(),
            },
            own_host: true,
        })
    }

    pub fn healthcheck(&self) -> Option<&Healthcheck> {
        self.healthcheck
            .as_ref()
            .filter(|c| c.enable != Some(false))
    }

    pub fn circuit_breaker(&self) -> Option<&CircuitBreaker> {
        self.circuit_breaker
            .as_ref()
            .filter(|c| c.enable != Some(false))
    }

    fn check(&self) -> Result<()> {
        for service in [
            Service::Lcd,
            Service::Rpc,
            Service::Grpc,
            Service::EvmRpc,
            Service::EvmRpcWs,
        ] {
            self.target(service)?;
        }
        match self.healthcheck() {
            Some(check) => check.service().map(drop),
            None => Ok(()),
        }
    }
}

impl Healthcheck {
    /// Which service of the node answers the check.
    pub fn service(&self) -> Result<Service> {
        Service::named(&self.service).ok_or_else(|| {
            Error::new(format!(
                "healthcheck.service: unknown value {:?} (want one of: lcd, \
                 rpc, evm_rpc, evm_rpc_ws)",
                self.service
            ))
        })
    }
}

fn fill<T: Default + PartialEq>(value: &mut T, default: T) {
    if *value == T::default() {
        *value = default;
    }
}

fn enabled(section: &Option<Value>) -> bool {
    section
        .as_ref()
        .and_then(|s| s.get("enable"))
        .is_some_and(|e| *e == Value::Bool(true))
}

fn yaml(error: serde_yaml::Error) -> Error {
    Error::new(format!("error in config file: {error}"))
}

/// A key without a value is a key left out, except in the params of a rule,
/// where `null` is something to compare with.
fn drop_nulls(value: &mut Value) {
    match value {
        Value::Mapping(map) => {
            map.retain(|_, v| !v.is_null());
            for (key, value) in map {
                if key.as_str() != Some("params") {
                    drop_nulls(value);
                }
            }
        }
        Value::Sequence(list) => list.iter_mut().for_each(drop_nulls),
        _ => {}
    }
}

/// Reads a duration such as `1m30s` the way Go does, except that it cannot be
/// negative.
pub fn parse_duration(text: &str) -> Result<Duration> {
    let bad = || Error::new(format!("invalid duration {text:?}"));
    let mut rest = text.strip_prefix('+').unwrap_or(text);
    if rest == "0" {
        return Ok(Duration::ZERO);
    }
    if rest.starts_with('-') {
        return Err(Error::new(format!("duration {text:?} is negative")));
    }
    if rest.is_empty() {
        return Err(bad());
    }
    let mut total = 0u128;
    while !rest.is_empty() {
        let end = rest
            .find(|c: char| !c.is_ascii_digit() && c != '.')
            .ok_or_else(bad)?;
        let (number, after) = rest.split_at(end);
        let end = after
            .find(|c: char| c.is_ascii_digit() || c == '.')
            .unwrap_or(after.len());
        let (unit, after) = after.split_at(end);
        let unit: u128 = match unit {
            "ns" => 1,
            "us" | "µs" | "μs" => 1_000,
            "ms" => 1_000_000,
            "s" => 1_000_000_000,
            "m" => 60_000_000_000,
            "h" => 3_600_000_000_000,
            _ => return Err(bad()),
        };
        let (whole, part) = number.split_once('.').unwrap_or((number, ""));
        if whole.is_empty() && part.is_empty() || whole.len() > 19 {
            return Err(bad());
        }
        let digits = |s: &str| match s {
            "" => Ok(0u128),
            s => s.parse().map_err(|_| bad()),
        };
        // More digits are less than a nanosecond.
        let part = &part[..part.len().min(15)];
        total += digits(whole)? * unit
            + digits(part)? * unit / 10u128.pow(part.len() as u32);
        rest = after;
    }
    let nanos = i64::try_from(total).map_err(|_| bad())?;
    Ok(Duration::from_nanos(nanos as u64))
}

fn duration<'de, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<Duration, D::Error> {
    parse_duration(&String::deserialize(d)?).map_err(de::Error::custom)
}

/// An option whose value, when given, is not `null`.
fn present<'de, D, T>(d: D) -> std::result::Result<Option<T>, D::Error>
where
    D: Deserializer<'de>,
    T: Deserialize<'de>,
{
    T::deserialize(d).map(Some)
}

/// `page: 1` and `prove: true` mean the text, as in Go.
fn texts<'de, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<BTreeMap<String, String>, D::Error> {
    BTreeMap::<String, Value>::deserialize(d)?
        .into_iter()
        .map(|(key, value)| {
            let text = match value {
                Value::String(s) => s,
                Value::Bool(b) => b.to_string(),
                Value::Number(n) if !n.is_f64() => n.to_string(),
                _ => {
                    return Err(de::Error::custom(format!(
                        "the value of {key:?} must be text, put it in quotes"
                    )))
                }
            };
            Ok((key, text))
        })
        .collect()
}

fn rate<'de, D: Deserializer<'de>>(d: D) -> std::result::Result<f64, D::Error> {
    let rate = match Value::deserialize(d)? {
        Value::Number(n) => n.as_f64().unwrap_or(f64::NAN),
        Value::String(s) => parse_rate(&s).map_err(de::Error::custom)?,
        _ => return Err(de::Error::custom("rate must be a number or string")),
    };
    if !rate.is_finite() || rate <= 0.0 {
        return Err(de::Error::custom(format!(
            "rateLimit.rate must be finite and positive (got {rate})"
        )));
    }
    Ok(rate)
}

/// `5`, `5/s`, `300/m`, `10/500ms`. Requests per second.
fn parse_rate(text: &str) -> Result<f64> {
    let (count, per) = text.split_once('/').unwrap_or((text, "s"));
    let count: f64 = count
        .trim()
        .parse()
        .map_err(|e| Error::new(format!("rate {text:?}: {e}")))?;
    let per = match per.trim() {
        "s" | "sec" | "second" => Duration::from_secs(1),
        "m" | "min" | "minute" => Duration::from_secs(60),
        "h" | "hour" => Duration::from_secs(3600),
        other => parse_duration(other).map_err(|_| {
            Error::new(format!("rate {text:?}: unrecognised unit {other:?}"))
        })?,
    };
    if per.is_zero() {
        return Err(Error::new(format!("rate {text:?}: non-positive period")));
    }
    Ok(count / per.as_secs_f64())
}

#[cfg(test)]
#[path = "config_test.rs"]
mod tests;
