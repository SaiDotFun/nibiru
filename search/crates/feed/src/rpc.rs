//! HTTP reads with retry and backoff.

use crate::decode::{
    decode_block, decode_header, source, Block, BlockResponse, Header,
};
use nibiru_search_types::{Error, Result};
use serde::{de::DeserializeOwned, Deserialize};
use std::io::Read;
use std::sync::Arc;
use std::time::{Duration, SystemTime};

const MAX_BODY: u64 = 256 << 20;
const MAX_BACKOFF: Duration = Duration::from_secs(30);

pub struct Client {
    agent: ureq::Agent,
    base: String,
    attempts: u32,
    backoff: Duration,
}

#[derive(Deserialize)]
struct Reply<T> {
    result: Option<T>,
    error: Option<RpcError>,
}

#[derive(Deserialize)]
struct RpcError {
    message: String,
    #[serde(default)]
    data: String,
}

#[derive(Deserialize)]
struct StatusResponse {
    node_info: NodeInfo,
    sync_info: SyncInfo,
}

#[derive(Deserialize)]
struct NodeInfo {
    network: String,
    version: String,
}

#[derive(Deserialize)]
struct SyncInfo {
    latest_block_height: String,
}

pub struct Status {
    pub chain_id: String,
    pub height: u64,
    pub base64_events: bool,
}

enum Failure {
    Retry {
        why: String,
        after: Option<Duration>,
    },
    Fatal(String),
}

impl Client {
    pub fn new(
        base: &str,
        attempts: u32,
        backoff: Duration,
        timeout: Duration,
    ) -> Self {
        let config = ureq::Agent::config_builder()
            .timeout_global(Some(timeout))
            .http_status_as_error(false)
            .tls_config(
                ureq::tls::TlsConfig::builder()
                    .unversioned_rustls_crypto_provider(Arc::new(
                        rustls::crypto::aws_lc_rs::default_provider(),
                    ))
                    .build(),
            )
            .build();
        Client {
            agent: config.into(),
            base: base.trim_end_matches('/').to_string(),
            attempts: attempts.max(1),
            backoff,
        }
    }

    pub fn status(&self) -> Result<Status> {
        let raw: StatusResponse = self.get("status")?;
        let height = raw.sync_info.latest_block_height.parse();
        Ok(Status {
            chain_id: raw.node_info.network,
            height: height
                .map_err(|e| Error::Source(format!("status height: {e}")))?,
            base64_events: raw
                .node_info
                .version
                .trim_start_matches('v')
                .starts_with("0.34."),
        })
    }

    pub fn header(&self, height: u64) -> Result<Header> {
        decode_header(self.block_response(height)?, height)
    }

    pub fn block(&self, height: u64, base64_events: bool) -> Result<Block> {
        let block = self.block_response(height)?;
        let results = self.get(&format!("block_results?height={height}"))?;
        decode_block(block, results, height, base64_events)
    }

    fn block_response(&self, height: u64) -> Result<BlockResponse> {
        let path = format!("block?height={height}");
        self.retry(&path, || {
            let response: BlockResponse = self.get_once(&path)?;
            match response.block {
                Some(_) => Ok(response),
                None => Err(retry(source(height, "missing on the node"))),
            }
        })
    }

    fn get<T: DeserializeOwned>(&self, path: &str) -> Result<T> {
        self.retry(path, || self.get_once(path))
    }

    fn retry<T>(
        &self,
        path: &str,
        mut call: impl FnMut() -> std::result::Result<T, Failure>,
    ) -> Result<T> {
        let mut attempt = 1;
        loop {
            let (why, after) = match call() {
                Ok(value) => return Ok(value),
                Err(Failure::Fatal(why)) => {
                    return Err(Error::Source(format!("{path}: {why}")))
                }
                Err(Failure::Retry { why, after }) => (why, after),
            };
            if attempt >= self.attempts {
                return Err(Error::Source(format!(
                    "{path}: {why} ({attempt} attempts)"
                )));
            }
            let wait =
                delay(self.backoff, attempt).max(after.unwrap_or_default());
            std::thread::sleep(wait.min(MAX_BACKOFF));
            attempt += 1;
        }
    }

    fn get_once<T: DeserializeOwned>(
        &self,
        path: &str,
    ) -> std::result::Result<T, Failure> {
        let mut response = self
            .agent
            .get(format!("{}/{path}", self.base))
            .call()
            .map_err(retry)?;
        let status = response.status();
        let after = response
            .headers()
            .get("retry-after")
            .and_then(|v| v.to_str().ok()?.parse().ok())
            .map(Duration::from_secs);
        let mut body = Vec::new();
        response
            .body_mut()
            .with_config()
            .limit(MAX_BODY)
            .reader()
            .read_to_end(&mut body)
            .map_err(retry)?;
        // A node answers errors with a JSON body and status 500. A proxy
        // answers with its own page, which is worth another try.
        let reply: Reply<T> =
            serde_json::from_slice(&body).map_err(|e| Failure::Retry {
                why: format!("HTTP {status}: {e}"),
                after,
            })?;
        match (reply.result, reply.error) {
            (_, Some(e)) => {
                let why = format!("{} {}", e.message, e.data);
                // Pruned heights do not come back. Other errors may come from
                // one lagging node behind a load balancer.
                if why.contains("lowest height is") {
                    Err(Failure::Fatal(why))
                } else {
                    Err(Failure::Retry { why, after })
                }
            }
            (Some(result), None) => Ok(result),
            (None, None) => Err(retry(format!("HTTP {status}: no result"))),
        }
    }
}

fn retry(why: impl std::fmt::Display) -> Failure {
    Failure::Retry {
        why: why.to_string(),
        after: None,
    }
}

/// Doubles per attempt, less up to a quarter so that readers spread out.
pub fn delay(base: Duration, attempt: u32) -> Duration {
    let full = base
        .saturating_mul(1 << (attempt - 1).min(16))
        .min(MAX_BACKOFF);
    let noise = SystemTime::UNIX_EPOCH
        .elapsed()
        .map_or(0, |d| d.subsec_micros() % 256);
    full - full / 4 * noise / 256
}
