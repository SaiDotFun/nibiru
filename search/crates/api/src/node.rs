//! Block bodies from the node. The store has no headers or commits.

use std::sync::Arc;
use std::time::{Duration, Instant};

use base64::prelude::{Engine as _, BASE64_STANDARD};
use nibiru_search_types::{Error, Result};
use serde::Deserialize;
use serde_json::value::RawValue;

const MAX_BODY: u64 = 256 << 20;

/// Reads blocks from the first server that has them.
pub struct Node {
    agent: ureq::Agent,
    urls: Vec<String>,
    timeout: Duration,
}

#[derive(Deserialize)]
struct Reply {
    result: Option<Box<RawValue>>,
    error: Option<ReplyError>,
}

#[derive(Deserialize)]
struct ReplyError {
    #[serde(default)]
    message: String,
    #[serde(default)]
    data: String,
}

impl Node {
    /// `timeout` limits one request, which also ends at its search's deadline.
    pub fn new(urls: Vec<String>, timeout: Duration) -> Self {
        let provider = Arc::new(rustls::crypto::aws_lc_rs::default_provider());
        let tls = ureq::tls::TlsConfig::builder()
            .unversioned_rustls_crypto_provider(provider);
        let config = ureq::Agent::config_builder()
            .http_status_as_error(false)
            .tls_config(tls.build())
            .build();
        let urls = urls
            .iter()
            .map(|url| url.trim_end_matches('/').to_string())
            .collect();
        Node {
            agent: config.into(),
            urls,
            timeout,
        }
    }

    /// The newest height of the first server, which is the one that is indexed.
    pub fn height(
        &self,
        deadline: Instant,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<u64> {
        check()?;
        let left = deadline
            .saturating_duration_since(Instant::now())
            .min(self.timeout);
        // A request cut off by the deadline is reported as that.
        self.status(left).or_else(|e| check().and(Err(e)))
    }

    fn status(&self, timeout: Duration) -> Result<u64> {
        #[derive(Deserialize)]
        struct Status {
            sync_info: SyncInfo,
        }
        #[derive(Deserialize)]
        struct SyncInfo {
            latest_block_height: String,
        }
        let fail = |e: String| {
            Error::Source(format!("asking for the height of the chain: {e}"))
        };
        let url = self.urls.first().ok_or_else(|| fail("no node".into()))?;
        let request = self
            .agent
            .get(format!("{url}/status"))
            .config()
            .timeout_global(Some(timeout));
        let mut response =
            request.build().call().map_err(|e| fail(e.to_string()))?;
        let body = response
            .body_mut()
            .read_to_vec()
            .map_err(|e| fail(e.to_string()))?;
        let reply: Reply =
            serde_json::from_slice(&body).map_err(|e| fail(e.to_string()))?;
        let result = reply.result.ok_or_else(|| fail("no result".into()))?;
        let status: Status = serde_json::from_str(result.get())
            .map_err(|e| fail(e.to_string()))?;
        status
            .sync_info
            .latest_block_height
            .parse()
            .map_err(|e| fail(format!("{e}")))
    }

    /// The result of `/block`, unchanged. `None` means that every server has
    /// pruned the block, or lacks it for another permanent reason. `check` runs
    /// before each request.
    pub fn block(
        &self,
        height: u64,
        deadline: Instant,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Option<Box<RawValue>>> {
        let mut failure = None;
        for url in &self.urls {
            check()?;
            let left = deadline.saturating_duration_since(Instant::now());
            match self.get(url, height, left.min(self.timeout)) {
                Ok(Some(block)) => return Ok(Some(block)),
                Ok(None) => {}
                Err(e) => failure = Some(e),
            }
        }
        // A request cut off by the deadline is reported as that.
        failure.map_or(Ok(None), |e| check().and(Err(e)))
    }

    fn get(
        &self,
        url: &str,
        height: u64,
        timeout: Duration,
    ) -> Result<Option<Box<RawValue>>> {
        let fail = |e: String| Error::Source(format!("block {height}: {e}"));
        let reply = self
            .request(&format!("{url}/block?height={height}"), timeout)
            .map_err(fail)?;
        match (reply.result, reply.error) {
            (_, Some(e)) if e.data.contains("lowest height is") => Ok(None),
            (_, Some(e)) => Err(fail(format!("{} {}", e.message, e.data))),
            (Some(result), None) => Ok(has_block(&result).then_some(result)),
            (None, None) => Err(fail("no result".into())),
        }
    }

    fn request(
        &self,
        url: &str,
        timeout: Duration,
    ) -> std::result::Result<Reply, String> {
        let request = self
            .agent
            .get(url)
            .config()
            .timeout_global(Some(timeout))
            .build();
        let mut response = request.call().map_err(|e| e.to_string())?;
        let body = response
            .body_mut()
            .with_config()
            .limit(MAX_BODY)
            .read_to_vec();
        let body = body.map_err(|e| e.to_string())?;
        serde_json::from_slice(&body)
            .map_err(|e| format!("HTTP {}: {e}", response.status()))
    }

    /// The first transactions in the mempool of the followed node, as many as it
    /// lists by default. Go looks for pending Ethereum transactions among these.
    pub fn pending(
        &self,
        deadline: Instant,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Vec<Vec<u8>>> {
        #[derive(Deserialize)]
        struct Mempool {
            txs: Option<Vec<String>>,
        }
        check()?;
        let read = || {
            let left = deadline
                .saturating_duration_since(Instant::now())
                .min(self.timeout);
            let url = self.urls.first().ok_or("no node")?;
            let reply = self.request(&format!("{url}/unconfirmed_txs"), left)?;
            if let Some(e) = reply.error {
                return Err(format!("{} {}", e.message, e.data));
            }
            let raw = reply.result.ok_or("no result")?;
            let mempool: Mempool =
                serde_json::from_str(raw.get()).map_err(|e| e.to_string())?;
            let decode =
                |tx| BASE64_STANDARD.decode(tx).map_err(|e| e.to_string());
            mempool.txs.unwrap_or_default().iter().map(decode).collect()
        };
        // A request cut off by the deadline is reported as that.
        read().or_else(|e: String| {
            check().and(Err(Error::Source(format!("mempool: {e}"))))
        })
    }

    /// The transactions of a block, for an inclusion proof.
    pub fn txs(
        &self,
        height: u64,
        deadline: Instant,
        check: &dyn Fn() -> Result<()>,
    ) -> Result<Option<Vec<Vec<u8>>>> {
        #[derive(Deserialize)]
        struct Body {
            block: Block,
        }
        #[derive(Deserialize)]
        struct Block {
            data: Data,
        }
        #[derive(Deserialize)]
        struct Data {
            txs: Option<Vec<String>>,
        }
        let Some(raw) = self.block(height, deadline, check)? else {
            return Ok(None);
        };
        let fail = |e: String| Error::Source(format!("block {height}: {e}"));
        let body: Body =
            serde_json::from_str(raw.get()).map_err(|e| fail(e.to_string()))?;
        let txs = body.block.data.txs.unwrap_or_default();
        let decode =
            |tx| BASE64_STANDARD.decode(tx).map_err(|e| fail(e.to_string()));
        txs.iter().map(decode).collect::<Result<_>>().map(Some)
    }
}

/// A node answers with a null block if it knows the height but not the body.
fn has_block(result: &RawValue) -> bool {
    #[derive(Deserialize)]
    struct Found {
        block: Option<serde::de::IgnoredAny>,
    }
    serde_json::from_str::<Found>(result.get())
        .is_ok_and(|found| found.block.is_some())
}
