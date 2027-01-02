//! The `NewBlock` subscription. It only speeds things up: every block it
//! misses is read over HTTP.

use crate::decode::{Block, NewBlock};
use crate::rpc::delay;
use serde::Deserialize;
use std::collections::BTreeMap;
use std::net::{TcpStream, ToSocketAddrs};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex, MutexGuard};
use std::time::{Duration, Instant};
use tungstenite::{
    client::IntoClientRequest, protocol::WebSocketConfig, Connector, Message,
};

const MAX_BLOCKS: usize = 256;
const MAX_BYTES: usize = 64 << 20;
const MAX_MESSAGE: usize = 256 << 20;
const CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
/// How often a waiting reader checks whether it should stop.
const TICK: Duration = Duration::from_millis(500);

/// Counters for logs and health checks.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct LiveStatus {
    pub connects: u64,
    pub blocks: u64,
    pub last_error: Option<String>,
}

#[derive(Default)]
pub struct State {
    /// Highest height the node is known to have.
    pub tip: u64,
    pub status: LiveStatus,
    blocks: BTreeMap<u64, (Block, usize)>,
    bytes: usize,
}

impl State {
    fn insert(&mut self, block: Block, size: usize) {
        self.remove(block.header.height);
        self.bytes += size;
        self.blocks.insert(block.header.height, (block, size));
        while self.blocks.len() > MAX_BLOCKS
            || (self.bytes > MAX_BYTES && self.blocks.len() > 1)
        {
            let (_, (_, size)) = self.blocks.pop_first().expect("not empty");
            self.bytes -= size;
        }
    }

    pub fn get(&self, height: u64) -> Option<&Block> {
        self.blocks.get(&height).map(|(block, _)| block)
    }

    pub fn remove(&mut self, height: u64) -> Option<Block> {
        let (block, size) = self.blocks.remove(&height)?;
        self.bytes -= size;
        Some(block)
    }
}

#[derive(Default)]
pub struct Live {
    state: Mutex<State>,
    pub changed: Condvar,
    pub stop: AtomicBool,
}

impl Live {
    pub fn lock(&self) -> MutexGuard<'_, State> {
        // Every update leaves the state whole, so a poisoned lock is usable.
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    pub fn raise_tip(&self, height: u64) -> u64 {
        let mut state = self.lock();
        if height > state.tip {
            state.tip = height;
            self.changed.notify_all();
        }
        state.tip
    }

    /// Stays subscribed until `stop`. A connection that delivers no block for
    /// `silence` is replaced, because proxies can drop events without closing.
    pub fn run(
        &self,
        url: &str,
        chain_id: &str,
        backoff: Duration,
        silence: Duration,
    ) {
        let mut failures = 0;
        while !self.stopped() {
            let before = self.lock().status.blocks;
            let error = match self.session(url, chain_id, silence) {
                Ok(()) => return,
                Err(e) => e,
            };
            let mut state = self.lock();
            failures = if state.status.blocks > before {
                1
            } else {
                failures + 1
            };
            state.status.last_error = Some(error);
            drop(state);
            let until = Instant::now() + delay(backoff, failures);
            while !self.stopped() && Instant::now() < until {
                std::thread::sleep(
                    TICK.min(until.saturating_duration_since(Instant::now())),
                );
            }
        }
    }

    fn stopped(&self) -> bool {
        self.stop.load(Ordering::Relaxed)
    }

    /// Returns `Ok` only when asked to stop.
    fn session(
        &self,
        url: &str,
        chain_id: &str,
        silence: Duration,
    ) -> Result<(), String> {
        let request = url.into_client_request().map_err(text)?;
        let host = request.uri().host().ok_or("URL has no host")?;
        let secure = request.uri().scheme_str() == Some("wss");
        let port =
            request
                .uri()
                .port_u16()
                .unwrap_or(if secure { 443 } else { 80 });
        let tcp = connect(host.trim_matches(['[', ']']), port)?;
        tcp.set_read_timeout(Some(CONNECT_TIMEOUT)).map_err(text)?;
        tcp.set_write_timeout(Some(CONNECT_TIMEOUT)).map_err(text)?;
        let socket = tcp.try_clone().map_err(text)?;
        let config = WebSocketConfig::default()
            .max_message_size(Some(MAX_MESSAGE))
            .max_frame_size(Some(MAX_MESSAGE));
        let (mut ws, _) = tungstenite::client_tls_with_config(
            request,
            tcp,
            Some(config),
            Some(tls()?),
        )
        .map_err(text)?;
        let subscribe = r#"{"jsonrpc":"2.0","id":1,"method":"subscribe","params":{"query":"tm.event='NewBlock'"}}"#;
        ws.send(Message::text(subscribe)).map_err(text)?;
        socket.set_read_timeout(Some(TICK)).map_err(text)?;
        self.lock().status.connects += 1;

        let mut heard = Instant::now();
        while !self.stopped() {
            match ws.read() {
                Ok(Message::Text(frame)) => {
                    if self.accept(&frame, chain_id)? {
                        heard = Instant::now();
                    }
                }
                Ok(Message::Close(_)) => {
                    return Err("node closed the connection".into())
                }
                Ok(_) => {}
                Err(tungstenite::Error::Io(e))
                    if matches!(
                        e.kind(),
                        std::io::ErrorKind::WouldBlock
                            | std::io::ErrorKind::TimedOut
                    ) => {}
                Err(e) => return Err(text(e)),
            }
            if heard.elapsed() > silence {
                return Err(format!("no block for {silence:?}"));
            }
        }
        Ok(())
    }

    /// Returns whether the frame carried a block.
    fn accept(&self, frame: &str, chain_id: &str) -> Result<bool, String> {
        #[derive(Deserialize)]
        struct Frame {
            result: Option<Payload>,
            error: Option<serde_json::Value>,
        }
        #[derive(Deserialize)]
        struct Payload {
            // Absent in the reply to the subscription itself.
            data: Option<NewBlock>,
        }
        let frame_len = frame.len();
        let frame: Frame = serde_json::from_str(frame).map_err(text)?;
        if let Some(error) = frame.error {
            return Err(format!("subscription failed: {error}"));
        }
        let Some(event) = frame.result.and_then(|r| r.data) else {
            return Ok(false);
        };
        let height = event.height();
        let block = event.decode().map_err(text)?;
        if block
            .as_ref()
            .is_some_and(|b| b.header.chain_id != chain_id)
        {
            return Err(format!("block {height} is from another chain"));
        }
        let mut state = self.lock();
        state.status.blocks += 1;
        if let Some(block) = block {
            state.insert(block, frame_len);
        }
        drop(state);
        self.raise_tip(height);
        Ok(true)
    }
}

fn connect(host: &str, port: u16) -> Result<TcpStream, String> {
    let mut last = format!("{host} has no address");
    for addr in (host, port).to_socket_addrs().map_err(text)? {
        match TcpStream::connect_timeout(&addr, CONNECT_TIMEOUT) {
            Ok(tcp) => return Ok(tcp),
            Err(e) => last = text(e),
        }
    }
    Err(last)
}

fn tls() -> Result<Connector, String> {
    let roots = rustls::RootCertStore::from_iter(
        webpki_roots::TLS_SERVER_ROOTS.iter().cloned(),
    );
    let provider = Arc::new(rustls::crypto::aws_lc_rs::default_provider());
    let config = rustls::ClientConfig::builder_with_provider(provider)
        .with_safe_default_protocol_versions()
        .map_err(text)?
        .with_root_certificates(roots)
        .with_no_client_auth();
    Ok(Connector::Rustls(Arc::new(config)))
}

fn text(e: impl std::fmt::Display) -> String {
    e.to_string()
}
