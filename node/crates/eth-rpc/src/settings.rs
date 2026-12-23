//! The `[json-rpc]` section of `app.toml`, with Go's names and defaults.

use std::time::Duration;

use serde::de::{Error as _, IgnoredAny};
use serde::{Deserialize, Deserializer};

use crate::api::Limits;
use crate::server::ServerLimits;

const NAMESPACES: [&str; 5] = ["eth", "net", "web3", "txpool", "debug"];
/// The node lowers a larger cap to this one without a word.
const MOST_GAS: u64 = 25_000_000;

/// How to serve the Ethereum RPC. Deserializing it from the section refuses,
/// with the name of the key, every value that would not have its effect.
#[derive(Clone, Debug, PartialEq, Deserialize)]
#[serde(try_from = "Section")]
pub struct Settings {
    /// Where to listen: `address`, and `ws-address` if it is another one. Empty
    /// unless `enable` is true. HTTP and WebSocket work at each of them.
    pub addresses: Vec<String>,
    pub limits: Limits,
    pub server: ServerLimits,
}

impl Default for Settings {
    fn default() -> Self {
        Section::default().try_into().expect("Go's defaults work")
    }
}

#[derive(Deserialize)]
#[serde(default, deny_unknown_fields, rename_all = "kebab-case")]
struct Section {
    enable: bool,
    address: String,
    ws_address: String,
    api: String,
    gas_cap: u64,
    #[serde(deserialize_with = "duration")]
    evm_timeout: Duration,
    eth_call_max_concurrent: u32,
    batch_request_limit: u32,
    batch_response_max_size: u32,
    filter_cap: u32,
    feehistory_cap: u32,
    logs_cap: u32,
    block_range_cap: u32,
    #[serde(deserialize_with = "duration")]
    http_timeout: Duration,
    #[serde(deserialize_with = "duration")]
    http_idle_timeout: Duration,
    allow_unprotected_txs: bool,
    max_open_connections: u32,
    /// The Go node reads these two and does nothing with them.
    #[serde(rename = "txfee-cap")]
    _txfee_cap: IgnoredAny,
    #[serde(rename = "fix-revert-gas-refund-height")]
    _fix_revert_gas_refund_height: IgnoredAny,
    /// The Go node uses it only with its flag `--metrics`.
    #[serde(rename = "metrics-address")]
    _metrics_address: IgnoredAny,
    /// `nibirud` always has its index of transactions.
    #[serde(rename = "enable-indexer")]
    _enable_indexer: IgnoredAny,
}

impl Default for Section {
    fn default() -> Self {
        Self {
            enable: false,
            address: "127.0.0.1:8545".into(),
            ws_address: "127.0.0.1:8546".into(),
            api: "eth,net,web3".into(),
            gas_cap: MOST_GAS,
            evm_timeout: Duration::from_secs(5),
            eth_call_max_concurrent: 0,
            batch_request_limit: 1000,
            batch_response_max_size: 25_000_000,
            filter_cap: 200,
            feehistory_cap: 100,
            logs_cap: 10_000,
            block_range_cap: 10_000,
            http_timeout: Duration::from_secs(30),
            http_idle_timeout: Duration::from_secs(120),
            allow_unprotected_txs: false,
            max_open_connections: 0,
            _txfee_cap: IgnoredAny,
            _fix_revert_gas_refund_height: IgnoredAny,
            _metrics_address: IgnoredAny,
            _enable_indexer: IgnoredAny,
        }
    }
}

impl TryFrom<Section> for Settings {
    type Error = String;

    fn try_from(s: Section) -> Result<Self, String> {
        let refuse =
            |key: &str, why: &str| Err(format!("json-rpc.{key}: {why}"));
        let mut addresses = vec![];
        for (key, address) in
            [("address", s.address), ("ws-address", s.ws_address)]
        {
            if !is_host_and_port(&address) {
                return refuse(key, &format!("{address:?} is not HOST:PORT"));
            }
            if s.enable && !addresses.contains(&address) {
                addresses.push(address);
            }
        }

        let names = s.api.split(',').filter(|_| !s.api.is_empty());
        let mut namespaces: Vec<String> = vec![];
        for name in names.map(str::trim) {
            if !NAMESPACES.contains(&name) {
                return refuse("api", &format!("unknown namespace {name:?}"));
            }
            if namespaces.iter().any(|n| n == name) {
                return refuse("api", &format!("{name:?} is there twice"));
            }
            namespaces.push(name.into());
        }
        if s.enable && namespaces.is_empty() {
            return refuse("api", "names no namespace");
        }

        if s.gas_cap > MOST_GAS {
            return refuse("gas-cap", &format!("the most is {MOST_GAS}"));
        }
        if s.feehistory_cap == 0 {
            return refuse("feehistory-cap", "must not be 0");
        }
        if s.eth_call_max_concurrent != 0 {
            return refuse("eth-call-max-concurrent", "only 0 is supported");
        }
        // Zero is no limit in Go.
        for (key, time) in [
            ("evm-timeout", s.evm_timeout),
            ("http-timeout", s.http_timeout),
        ] {
            if time.is_zero() {
                return refuse(key, "must not be 0, this node needs a limit");
            }
        }

        let limits = ServerLimits::default();
        // Zero is the default in Go.
        let or = |value: u32, default: usize| match value {
            0 => default,
            value => value as usize,
        };
        Ok(Self {
            addresses,
            limits: Limits {
                namespaces,
                gas: s.gas_cap,
                call_time: s.evm_timeout,
                filters: s.filter_cap as usize,
                fee_history: s.feehistory_cap.into(),
                logs: s.logs_cap as usize,
                log_blocks: s.block_range_cap.into(),
                allow_unprotected_txs: s.allow_unprotected_txs,
                ..Default::default()
            },
            server: ServerLimits {
                batch: or(s.batch_request_limit, limits.batch),
                batch_response: or(
                    s.batch_response_max_size,
                    limits.batch_response,
                ),
                time: s.http_timeout,
                // As in Go's HTTP server.
                idle_time: match s.http_idle_timeout.is_zero() {
                    true => s.http_timeout,
                    false => s.http_idle_timeout,
                },
                // Zero is no limit in Go, and our own limit here.
                connections: or(s.max_open_connections, limits.connections),
                ..limits
            },
        })
    }
}

fn is_host_and_port(address: &str) -> bool {
    let parts = address.rsplit_once(':');
    parts.is_some_and(|(host, port)| {
        !host.is_empty() && !host.contains('/') && port.parse::<u16>().is_ok()
    })
}

/// Go writes durations like `1m30s`.
fn duration<'de, D: Deserializer<'de>>(d: D) -> Result<Duration, D::Error> {
    let text = String::deserialize(d)?;
    humantime::parse_duration(&text).map_err(D::Error::custom)
}

#[cfg(test)]
#[path = "settings_test.rs"]
mod tests;
