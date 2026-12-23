//! The rules, ready to be matched.

use std::collections::{BTreeMap, HashMap};
use std::net::IpAddr;
use std::str::FromStr;
use std::sync::Arc;
use std::time::Duration;

use hyper::header::{HeaderMap, HeaderName, HOST};
use serde_json::Value;

use crate::config::{
    Action, Cache, Config, Error, GrpcRule, HttpRule, JsonRpcRule, Match,
    RateLimit, Result, RuleAuth, RuleCache, Scope,
};
use crate::glob::Glob;
use crate::gojson;
use crate::limit::{Client, Limiter};
use crate::query::Query;

/// Everything that a changed config file replaces in a running proxy.
pub struct Rules {
    pub lcd: Section<HttpMatch>,
    pub rpc: Section<HttpMatch>,
    pub jsonrpc: Section<CallMatch>,
    pub grpc: Section<Methods>,
    pub evm_http: Section<HttpMatch>,
    pub evm_rpc: Section<CallMatch>,
    pub evm_ws: Section<CallMatch>,
    pub max_batch: usize,
    pub trusted_proxies: Vec<Cidr>,
}

pub struct Section<M> {
    pub default: Action,
    /// By priority.
    pub rules: Vec<Rule<M>>,
}

pub struct Rule<M> {
    pub matches: M,
    pub action: Action,
    /// The tag, or `r-` and the fingerprint.
    pub id: Arc<str>,
    /// The same number as in Go. Changes with every setting of the rule.
    pub fingerprint: u64,
    /// `None` when caching is off.
    pub cache: Option<CachePolicy>,
    limit: Option<(Scope, Arc<Limiter>)>,
}

/// The cache settings of a rule, with the global ones filled in.
#[derive(Clone, Debug)]
#[cfg_attr(test, derive(Default))]
pub struct CachePolicy {
    pub ttl: Duration,
    pub stale: Duration,
    pub coalesce: bool,
    pub errors: CachedErrors,
    /// Zero means that a timeout has no cooldown.
    pub cooldown: Duration,
    pub empty_result: bool,
    /// More headers to keep, in lower case.
    pub preserve_headers: Vec<HeaderName>,
    /// Request headers that are part of the key.
    pub key_headers: Vec<HeaderName>,
    /// gRPC: the request message is not part of the key.
    pub method_only: bool,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum CachedErrors {
    #[default]
    None,
    All,
    /// EVM reverts.
    Deterministic,
    /// EVM reverts, and running out of the gas that this node allows.
    NodeConfig,
}

impl Rules {
    /// `old` lends its rate limits to the rules that did not change.
    pub fn new(config: &Config, old: Option<&Self>) -> Result<Self> {
        let cache = &config.cache;
        let http = |name, default, rules: &[HttpRule], old| {
            section(default, rules, old, |r| compile_http(r, cache))
                .map_err(|e: Error| e.at(name))
        };
        let calls = |name, default, rules: &[JsonRpcRule], old| {
            section(default, rules, old, |r| compile_call(r, cache))
                .map_err(|e: Error| e.at(name))
        };
        let (rpc, evm) = (&config.rpc, &config.evm);
        Ok(Self {
            lcd: http(
                "lcd",
                config.lcd.default,
                &config.lcd.rules,
                old.map(|o| &o.lcd),
            )?,
            rpc: http("rpc", rpc.default, &rpc.rules, old.map(|o| &o.rpc))?,
            jsonrpc: calls(
                "rpc.jsonrpc",
                rpc.jsonrpc.default,
                &rpc.jsonrpc.rules,
                old.map(|o| &o.jsonrpc),
            )?,
            grpc: section(
                config.grpc.default,
                &config.grpc.rules,
                old.map(|o| &o.grpc),
                |r| compile_grpc(r, cache),
            )
            .map_err(|e| e.at("grpc"))?,
            evm_http: http(
                "evm.rpc.httpRules",
                evm.rpc.default,
                &evm.rpc.http_rules,
                old.map(|o| &o.evm_http),
            )?,
            evm_rpc: calls(
                "evm.rpc",
                evm.rpc.default,
                &evm.rpc.rules,
                old.map(|o| &o.evm_rpc),
            )?,
            evm_ws: calls(
                "evm.ws",
                evm.ws.default,
                &evm.ws.rules,
                old.map(|o| &o.evm_ws),
            )?,
            max_batch: config.max_batch(),
            trusted_proxies: config.server.trusted_proxies()?,
        })
    }
}

impl<M> Rule<M> {
    /// Takes a token from the bucket of the client, if the rule has a limit.
    pub fn take(&self, client: IpAddr) -> std::result::Result<(), Duration> {
        let Some((scope, limiter)) = &self.limit else {
            return Ok(());
        };
        let client = match scope {
            Scope::Global => Client::All,
            // Nobody has an identity while `auth` is off.
            Scope::PerIp | Scope::PerIdentity | Scope::Compound => {
                Client::Ip(client)
            }
        };
        limiter.take(client, std::time::Instant::now())
    }
}

struct Compiled<M> {
    priority: i64,
    action: Action,
    tag: String,
    fingerprint: u64,
    matches: M,
    cache: Option<CachePolicy>,
    limit: Option<RateLimit>,
}

fn section<C, M>(
    default: Action,
    rules: &[C],
    old: Option<&Section<M>>,
    compile: impl Fn(&C) -> Result<Compiled<M>>,
) -> Result<Section<M>> {
    let mut compiled = rules.iter().map(compile).collect::<Result<Vec<_>>>()?;
    compiled.sort_by_key(|r| r.priority);
    let mut limiters: HashMap<u64, Arc<Limiter>> = old
        .into_iter()
        .flat_map(|o| &o.rules)
        .filter_map(|r| Some((r.fingerprint, r.limit.as_ref()?.1.clone())))
        .collect();
    let rules = compiled
        .into_iter()
        .map(|r| Rule {
            matches: r.matches,
            action: r.action,
            id: match r.tag.is_empty() {
                true => format!("r-{:x}", r.fingerprint).into(),
                false => r.tag.into(),
            },
            fingerprint: r.fingerprint,
            cache: r.cache,
            limit: r.limit.map(|l| {
                let limiter = limiters
                    .entry(r.fingerprint)
                    .or_insert_with(|| Arc::new(Limiter::new(l.rate, l.burst)));
                (l.scope, limiter.clone())
            }),
        })
        .collect();
    Ok(Section { default, rules })
}

/// What a rule looks at in an HTTP request.
pub struct HttpView<'a> {
    pub method: &'a str,
    /// Decoded.
    pub path: &'a str,
    pub query: &'a Query,
    pub headers: &'a HeaderMap,
    pub source: IpAddr,
}

#[derive(Debug, Default)]
pub struct HttpMatch {
    all: Vec<HttpMatch>,
    any: Vec<HttpMatch>,
    none: Vec<HttpMatch>,
    /// In upper case.
    methods: Vec<String>,
    paths: Vec<Glob>,
    query: Vec<(String, Expect)>,
    headers: Vec<(HeaderName, Expect)>,
    source: Option<Cidr>,
}

#[derive(Debug)]
enum Expect {
    Present,
    Absent,
    Value(Glob),
}

impl Expect {
    /// `keywords`: whether `present` and `absent` have their special meaning.
    fn new(text: &str, keywords: bool) -> Result<Self> {
        Ok(match text {
            "present" if keywords => Self::Present,
            "absent" if keywords => Self::Absent,
            text if text.contains(['*', '?', '[']) => {
                Self::Value(Glob::new(text, "")?)
            }
            text => Self::Value(Glob::Exact(text.into())),
        })
    }

    fn holds(&self, value: Option<&str>) -> bool {
        match (self, value) {
            (Self::Present, value) => value.is_some(),
            (Self::Absent, value) => value.is_none(),
            (Self::Value(glob), Some(value)) => glob.matches(value),
            (Self::Value(_), None) => false,
        }
    }
}

impl HttpMatch {
    fn new(m: &Match, keywords: bool) -> Result<Self> {
        let children = |name: &str, list: &[Match]| {
            list.iter()
                .enumerate()
                .map(|(i, m)| {
                    Self::new(m, true).map_err(|e| e.at(format!("{name}[{i}]")))
                })
                .collect::<Result<Vec<_>>>()
        };
        let one = |single: &str, list: &[String]| {
            Some(single.to_string())
                .filter(|s| !s.is_empty())
                .into_iter()
                .chain(list.iter().cloned())
                .collect::<Vec<_>>()
        };
        Ok(Self {
            all: children("all", &m.all)?,
            any: children("any", &m.any)?,
            none: children("none", &m.none)?,
            methods: one(&m.method, &m.methods)
                .iter()
                .map(|m| m.to_uppercase())
                .collect(),
            paths: one(&m.path, &m.paths)
                .iter()
                .map(|p| {
                    Glob::new(p, "/").map_err(|e| e.at(format!("path {p:?}")))
                })
                .collect::<Result<_>>()?,
            query: m
                .query
                .iter()
                .map(|(key, value)| {
                    Expect::new(value, keywords)
                        .map(|e| (key.clone(), e))
                        .map_err(|e| e.at(format!("query[{key:?}]")))
                })
                .collect::<Result<_>>()?,
            headers: m
                .header
                .iter()
                .map(|(key, value)| {
                    let place = format!("header[{key:?}]");
                    let name = header_name(key).map_err(|e| e.at(&place))?;
                    let expect =
                        Expect::new(value, true).map_err(|e| e.at(&place))?;
                    Ok((name, expect))
                })
                .collect::<Result<_>>()?,
            source: match m.source_ip.as_str() {
                "" => None,
                ip => Some(ip.parse().map_err(|e: Error| e.at("sourceIP"))?),
            },
        })
    }

    pub fn matches(&self, request: &HttpView) -> bool {
        let method = || request.method.to_uppercase();
        self.all.iter().all(|m| m.matches(request))
            && (self.any.is_empty()
                || self.any.iter().any(|m| m.matches(request)))
            && !self.none.iter().any(|m| m.matches(request))
            && (self.methods.is_empty() || self.methods.contains(&method()))
            && (self.paths.is_empty()
                || self.paths.iter().any(|p| p.matches(request.path)))
            && self.query.iter().all(|(key, expect)| {
                expect.holds(request.query.get(key).as_deref())
            })
            && self.headers.iter().all(|(name, expect)| {
                let value = request
                    .headers
                    .get(name)
                    // Go keeps the host apart from the headers.
                    .filter(|_| name != HOST)
                    .map(|v| String::from_utf8_lossy(v.as_bytes()));
                expect.holds(value.as_deref())
            })
            && self
                .source
                .as_ref()
                .is_none_or(|s| s.contains(request.source))
    }
}

fn header_name(name: &str) -> Result<HeaderName> {
    HeaderName::from_str(name)
        .map_err(|_| Error::new(format!("invalid HTTP header name {name:?}")))
}

/// An address, or a range of them.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Cidr {
    ip: IpAddr,
    bits: u8,
}

impl FromStr for Cidr {
    type Err = Error;

    fn from_str(text: &str) -> Result<Self> {
        let bad = || Error::new(format!("invalid IP or CIDR {text:?}"));
        let (ip, bits) = match text.split_once('/') {
            Some((ip, bits)) => (ip, Some(bits)),
            None => (text, None),
        };
        let ip: IpAddr = ip.parse().map_err(|_| bad())?;
        let most = if ip.is_ipv4() { 32 } else { 128 };
        let bits = match bits {
            Some(bits) => bits.parse().map_err(|_| bad())?,
            None => most,
        };
        if bits > most {
            return Err(bad());
        }
        Ok(Self { ip, bits })
    }
}

impl Cidr {
    pub fn contains(&self, ip: IpAddr) -> bool {
        // Shifting by all the bits is not allowed, and nothing is left then.
        match (self.ip, ip.to_canonical()) {
            (IpAddr::V4(a), IpAddr::V4(b)) => (a.to_bits() ^ b.to_bits())
                .checked_shr(32 - u32::from(self.bits))
                .is_none_or(|different| different == 0),
            (IpAddr::V6(a), IpAddr::V6(b)) => (a.to_bits() ^ b.to_bits())
                .checked_shr(128 - u32::from(self.bits))
                .is_none_or(|different| different == 0),
            _ => false,
        }
    }
}

/// The address of the client. Behind trusted proxies it is the last one in
/// `X-Forwarded-For` that is not such a proxy.
pub fn source_ip(peer: IpAddr, headers: &HeaderMap, trusted: &[Cidr]) -> IpAddr {
    let peer = peer.to_canonical();
    let trusts = |ip| trusted.iter().any(|t| t.contains(ip));
    if !trusts(peer) {
        return peer;
    }
    let hops: Vec<&str> = headers
        .get_all("x-forwarded-for")
        .iter()
        .flat_map(|v| v.to_str().unwrap_or("").split(','))
        .collect();
    if hops.is_empty() {
        return headers
            .get("x-real-ip")
            .and_then(|v| host_ip(v.to_str().ok()?))
            .unwrap_or(peer);
    }
    let mut source = peer;
    for hop in hops.into_iter().rev() {
        if !trusts(source) {
            break;
        }
        match host_ip(hop) {
            Some(ip) => source = ip,
            None => return peer,
        }
    }
    source
}

/// An address with or without a port.
fn host_ip(text: &str) -> Option<IpAddr> {
    let text = text.trim();
    let ip = match text.strip_prefix('[') {
        Some(rest) => rest.split(']').next()?,
        None if text.matches(':').count() == 1 => text.split(':').next()?,
        None => text,
    };
    ip.parse().ok().map(|ip: IpAddr| ip.to_canonical())
}

/// Globs with the texts that the config has for them. Without any, all names
/// match.
#[derive(Debug, Default)]
pub struct Methods(Vec<(Arc<str>, Glob)>);

impl Methods {
    fn new(patterns: &[String], separators: &str) -> Result<Self> {
        patterns
            .iter()
            .map(|p| {
                Glob::new(p, separators)
                    .map(|g| (p.as_str().into(), g))
                    .map_err(|e| e.at(format!("method {p:?}")))
            })
            .collect::<Result<_>>()
            .map(Self)
    }

    pub fn matches(&self, method: &str) -> bool {
        self.0.is_empty() || self.0.iter().any(|(_, g)| g.matches(method))
    }

    /// What metrics call the method: only names from the config, so clients
    /// cannot create new ones.
    pub fn label(&self, method: &str) -> Option<&Arc<str>> {
        let exact = self.0.iter().find(|(text, _)| **text == *method);
        exact
            .or_else(|| self.0.iter().find(|(_, g)| g.matches(method)))
            .map(|(text, _)| text)
    }
}

/// Matches JSON-RPC calls.
#[derive(Debug)]
pub struct CallMatch {
    pub methods: Methods,
    params: Params,
}

#[derive(Debug)]
enum Params {
    Any,
    /// These have to be there. Others may be.
    Named(Vec<(String, Scalar)>),
    /// The first ones.
    List(Vec<Scalar>),
}

#[derive(Debug)]
enum Scalar {
    Null,
    Bool(bool),
    Number(f64),
    Text(Glob),
}

impl Scalar {
    fn matches(&self, value: &Value) -> bool {
        match (self, value) {
            (Self::Null, Value::Null) => true,
            (Self::Bool(a), Value::Bool(b)) => a == b,
            (Self::Number(a), Value::Number(b)) => {
                b.as_f64().and_then(exact) == Some(*a)
            }
            (Self::Text(glob), Value::String(s)) => glob.matches(s),
            _ => false,
        }
    }
}

/// A whole number that a float cannot hold exactly matches nothing.
fn exact(number: f64) -> Option<f64> {
    const MOST: f64 = 9_007_199_254_740_991.0;
    let whole = number.fract() == 0.0;
    (number.is_finite() && (!whole || number.abs() <= MOST)).then_some(number)
}

impl CallMatch {
    /// `params` is asked for only when the rule looks at them.
    pub fn matches<'a>(
        &self,
        method: &str,
        params: impl FnOnce() -> &'a Value,
    ) -> bool {
        self.methods.matches(method)
            && match &self.params {
                Params::Any => true,
                Params::Named(want) => params().as_object().is_some_and(|p| {
                    want.iter().all(|(key, scalar)| {
                        p.get(key).is_some_and(|v| scalar.matches(v))
                    })
                }),
                Params::List(want) => params().as_array().is_some_and(|p| {
                    p.len() >= want.len()
                        && want.iter().zip(p).all(|(s, v)| s.matches(v))
                }),
            }
    }
}

/// Also returns the params as JSON, for the fingerprint.
fn compile_params(params: &serde_yaml::Value) -> Result<(Params, Value)> {
    use serde_yaml::Value as Yaml;
    let scalar = |place: String, value: &Yaml| {
        let bad = |why: String| Error::new(why).at(&place);
        Ok(match value {
            Yaml::Null => (Scalar::Null, Value::Null),
            Yaml::Bool(b) => (Scalar::Bool(*b), Value::Bool(*b)),
            Yaml::String(s) => (
                Scalar::Text(Glob::new(s, "/").map_err(|e| e.at(&place))?),
                Value::String(s.clone()),
            ),
            Yaml::Number(n) => {
                let number = n.as_f64().and_then(exact).ok_or_else(|| {
                    bad(format!("{n} is outside the exact JSON range"))
                })?;
                (Scalar::Number(number), number.into())
            }
            _ => return Err(bad("params predicates must be flat".into())),
        })
    };
    match params {
        Yaml::Null => Ok((Params::Any, Value::Null)),
        Yaml::Mapping(map) => {
            let mut want = Vec::new();
            let mut json = serde_json::Map::new();
            for (key, value) in map {
                let key = key.as_str().ok_or_else(|| {
                    Error::new("params: the names must be text")
                })?;
                let (scalar, value) = scalar(format!("params[{key:?}]"), value)?;
                want.push((key.to_string(), scalar));
                json.insert(key.into(), value);
            }
            let params = match want.is_empty() {
                true => Params::Any,
                false => Params::Named(want),
            };
            Ok((params, json.into()))
        }
        Yaml::Sequence(list) => {
            let (want, json): (Vec<_>, Vec<_>) = list
                .iter()
                .enumerate()
                .map(|(i, value)| scalar(format!("params[{i}]"), value))
                .collect::<Result<Vec<_>>>()?
                .into_iter()
                .unzip();
            let params = match want.is_empty() {
                true => Params::Any,
                false => Params::List(want),
            };
            Ok((params, json.into()))
        }
        _ => Err(Error::new("params: want a map or a list")),
    }
}

fn action(action: Option<Action>) -> Result<Action> {
    action
        .ok_or_else(|| Error::new("action \"\" is invalid (want allow or deny)"))
}

fn compile_http(rule: &HttpRule, cache: &Cache) -> Result<Compiled<HttpMatch>> {
    let compile = || {
        let action = action(rule.action)?;
        let mut m = rule.matches.clone().unwrap_or_default();
        // The older form of a rule, where these words are plain values.
        let keywords = !m.query.is_empty() || rule.query.is_empty();
        m.paths.extend(rule.paths.iter().cloned());
        m.methods.extend(rule.methods.iter().cloned());
        m.query.extend(rule.query.clone());
        let mut print = Fingerprint::new();
        print.int(rule.priority);
        print.text(action.as_str());
        print.text("match:");
        print.matches(&m);
        if let Some(c) = &rule.cache {
            print.text("cache:");
            print.cache(c, true);
            print.texts(&c.preserve_headers);
            print.texts(&http_key_headers(c));
            print.cache_features(c);
        }
        print.limit(&rule.rate_limit);
        let cache = policy(rule.cache.as_ref(), cache, Kind::Http)?;
        Ok(Compiled {
            priority: rule.priority,
            action,
            tag: rule.tag.clone(),
            fingerprint: print.0,
            matches: HttpMatch::new(&m, keywords)?,
            cache,
            // A request that the rule denies takes no token.
            limit: match action {
                Action::Allow => rule.rate_limit.clone(),
                Action::Deny => None,
            },
        })
    };
    compile().map_err(|e: Error| {
        e.at(format!("http rule (priority {})", rule.priority))
    })
}

fn compile_call(
    rule: &JsonRpcRule,
    cache: &Cache,
) -> Result<Compiled<CallMatch>> {
    let compile = || {
        let action = action(rule.action)?;
        let (params, json) = compile_params(&rule.params)?;
        let mut print = Fingerprint::new();
        print.text(action.as_str());
        print.texts(&rule.methods);
        print.int(rule.priority);
        if !json.is_null() {
            print.text(&gojson::to_string(&json));
        }
        if let Some(c) = &rule.cache {
            print.text("cache:");
            print.cache(c, true);
            print.cache_features(c);
        }
        print.limit(&rule.rate_limit);
        print.auth(&rule.auth);
        Ok(Compiled {
            priority: rule.priority,
            action,
            tag: rule.tag.clone(),
            fingerprint: print.0,
            matches: CallMatch {
                methods: Methods::new(&rule.methods, "")?,
                params,
            },
            cache: policy(rule.cache.as_ref(), cache, Kind::JsonRpc)?,
            limit: rule.rate_limit.clone(),
        })
    };
    compile().map_err(|e: Error| {
        e.at(format!("jsonrpc rule (priority {})", rule.priority))
    })
}

fn compile_grpc(rule: &GrpcRule, cache: &Cache) -> Result<Compiled<Methods>> {
    let compile = || {
        let action = action(rule.action)?;
        let mut print = Fingerprint::new();
        print.int(rule.priority);
        print.text(action.as_str());
        print.texts(&rule.methods);
        if let Some(c) = &rule.cache {
            print.cache(c, false);
            print.cache_features(c);
        }
        print.limit(&rule.rate_limit);
        print.auth(&rule.auth);
        Ok(Compiled {
            priority: rule.priority,
            action,
            tag: rule.tag.clone(),
            fingerprint: print.0,
            matches: Methods::new(&rule.methods, "/")?,
            cache: policy(rule.cache.as_ref(), cache, Kind::Grpc)?,
            limit: rule.rate_limit.clone(),
        })
    };
    compile().map_err(|e: Error| {
        e.at(format!("grpc rule (priority {})", rule.priority))
    })
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Kind {
    Http,
    JsonRpc,
    Grpc,
}

/// Checks the cache settings also when caching is off.
fn policy(
    rule: Option<&RuleCache>,
    global: &Cache,
    kind: Kind,
) -> Result<Option<CachePolicy>> {
    let Some(rule) = rule else {
        return Ok(None);
    };
    let bad = |why: &str| Err(Error::new(format!("cache.{why}")));
    let coalesce = rule.coalesce.or(global.coalesce).unwrap_or(true);
    if !rule.timeout_cooldown.is_zero() {
        if rule.cache_error {
            return bad(
                "timeoutCooldown cannot be combined with cache.cacheError",
            );
        }
        if kind == Kind::Grpc || !rule.enable {
            return bad("timeoutCooldown requires HTTP or JSON-RPC caching");
        }
        if !coalesce {
            return bad("timeoutCooldown requires coalescing");
        }
    }
    let errors =
        match rule.cache_error_class.as_str() {
            "" if rule.cache_error => CachedErrors::All,
            "" => CachedErrors::None,
            class
                if kind == Kind::JsonRpc && rule.enable && !rule.cache_error =>
            {
                match class {
                    "deterministic" => CachedErrors::Deterministic,
                    "node-config" => CachedErrors::NodeConfig,
                    _ => return bad(
                        "cacheErrorClass must be deterministic or node-config",
                    ),
                }
            }
            _ => return bad(
                "cacheErrorClass requires a JSON-RPC rule with cache.enable: \
                 true and cacheError off",
            ),
        };
    if rule.disable_stale_while_revalidate
        && !rule.stale_while_revalidate.is_zero()
    {
        return bad(
            "staleWhileRevalidate and cache.disableStaleWhileRevalidate are \
             both set",
        );
    }
    let method_only = match rule.key_mode.as_str() {
        "method-only" if kind == Kind::Grpc => true,
        "canonical" if kind == Kind::Grpc => {
            return bad(
                "keyMode canonical is not supported by the Rust version of \
                 CosmoGuard",
            )
        }
        "" | "raw" => false,
        _ if kind != Kind::Grpc => false,
        _ => return bad("keyMode: want one of raw, method-only"),
    };
    let names = |list: &[String]| {
        list.iter()
            .map(|n| header_name(n).map_err(|e| e.at("cache")))
            .collect::<Result<Vec<_>>>()
    };
    let key_headers = match kind {
        Kind::Http => names(&http_key_headers(rule))?,
        Kind::JsonRpc => Vec::new(),
        Kind::Grpc => match &rule.key_metadata {
            Some(keys) => names(keys)?,
            None => vec![HeaderName::from_static(BLOCK_HEIGHT)],
        },
    };
    Ok(rule.enable.then_some(CachePolicy {
        ttl: match rule.ttl.is_zero() {
            true => global.ttl,
            false => rule.ttl,
        },
        stale: match rule.stale_while_revalidate {
            _ if rule.disable_stale_while_revalidate => Duration::ZERO,
            Duration::ZERO => global.stale_while_revalidate,
            stale => stale,
        },
        coalesce,
        errors,
        cooldown: rule.timeout_cooldown,
        empty_result: rule.cache_empty_result,
        preserve_headers: names(&rule.preserve_headers)?,
        key_headers,
        method_only,
    }))
}

const BLOCK_HEIGHT: &str = "x-cosmos-block-height";

/// In lower case, sorted, each one once.
fn http_key_headers(rule: &RuleCache) -> Vec<String> {
    let mut keys = match &rule.key_metadata {
        Some(keys) => keys.iter().map(|k| k.to_lowercase()).collect(),
        None => vec![
            format!("grpc-metadata-{BLOCK_HEIGHT}"),
            BLOCK_HEIGHT.to_string(),
        ],
    };
    keys.sort();
    keys.dedup();
    keys
}

/// FNV-1a over the settings of a rule, in the order that Go uses. The ID of a
/// rule without a tag comes from it, so dashboards keep working.
struct Fingerprint(u64);

impl Fingerprint {
    fn new() -> Self {
        Self(0xcbf2_9ce4_8422_2325)
    }

    fn bytes(&mut self, bytes: &[u8]) {
        for &byte in bytes {
            self.0 = (self.0 ^ u64::from(byte)).wrapping_mul(0x100_0000_01b3);
        }
    }

    fn int(&mut self, n: i64) {
        self.bytes(&n.to_le_bytes());
    }

    fn flag(&mut self, flag: bool) {
        self.bytes(&[flag.into()]);
    }

    fn text(&mut self, text: &str) {
        self.int(text.len() as i64);
        self.bytes(text.as_bytes());
    }

    fn texts(&mut self, texts: &[String]) {
        let mut sorted: Vec<&String> = texts.iter().collect();
        sorted.sort();
        self.int(sorted.len() as i64);
        for text in sorted {
            self.text(text);
        }
    }

    fn map(&mut self, map: &BTreeMap<String, String>) {
        self.int(map.len() as i64);
        for (key, value) in map {
            self.text(key);
            self.text(value);
        }
    }

    fn matches(&mut self, m: &Match) {
        for (name, list) in
            [("all:", &m.all), ("any:", &m.any), ("none:", &m.none)]
        {
            self.text(name);
            self.int(list.len() as i64);
            for child in list {
                self.matches(child);
            }
        }
        self.text("method:");
        self.text(&m.method);
        self.texts(&m.methods);
        self.text("path:");
        self.text(&m.path);
        self.texts(&m.paths);
        self.text("query:");
        self.map(&m.query);
        self.text("header:");
        self.map(&m.header);
        self.text("sourceIP:");
        self.text(&m.source_ip);
    }

    fn cache(&mut self, c: &RuleCache, empty_result: bool) {
        self.flag(c.enable);
        self.int(c.ttl.as_nanos() as i64);
        self.flag(c.cache_error);
        if empty_result {
            self.flag(c.cache_empty_result);
        }
    }

    fn cache_features(&mut self, c: &RuleCache) {
        self.flag(c.coalesce.is_some());
        if let Some(coalesce) = c.coalesce {
            self.flag(coalesce);
        }
        self.int(c.stale_while_revalidate.as_nanos() as i64);
        self.flag(c.disable_stale_while_revalidate);
        if !c.cache_error_class.is_empty() || !c.timeout_cooldown.is_zero() {
            self.text(&c.cache_error_class);
            self.text(&go_duration(c.timeout_cooldown));
        }
    }

    fn limit(&mut self, limit: &Option<RateLimit>) {
        if let Some(limit) = limit {
            self.text("rl:");
            self.text(&limit.rate.to_string());
            self.int(limit.burst.into());
            self.text(limit.scope.as_str());
        }
    }

    fn auth(&mut self, auth: &Option<RuleAuth>) {
        if let Some(auth) = auth {
            self.text("auth:");
            if let Some(require) = auth.require {
                self.flag(require);
            }
            self.texts(&auth.scopes);
            self.texts(&auth.identities);
        }
    }
}

/// Go's text for a duration, such as `1m30s` and `1.5ms`.
fn go_duration(d: Duration) -> String {
    let nanos = d.as_nanos();
    match nanos {
        0 => "0s".into(),
        1..=999 => format!("{nanos}ns"),
        1_000..=999_999 => format!("{}µs", nanos as f64 / 1e3),
        1_000_000..=999_999_999 => format!("{}ms", nanos as f64 / 1e6),
        _ => {
            let whole = d.as_secs();
            let (hours, minutes) = (whole / 3600, whole / 60 % 60);
            let mut out = String::new();
            if hours > 0 {
                out += &format!("{hours}h");
            }
            if whole >= 60 {
                out += &format!("{minutes}m");
            }
            out += &(whole % 60).to_string();
            if d.subsec_nanos() > 0 {
                let part = format!("{:09}", d.subsec_nanos());
                out += &format!(".{}", part.trim_end_matches('0'));
            }
            out + "s"
        }
    }
}

#[cfg(test)]
#[path = "rules_test.rs"]
mod tests;
