//! HTTP connections with the limits of the Go node, for any Axum router.

use std::convert::Infallible;
use std::io;
use std::net::SocketAddr;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::task::{ready, Context, Poll};
use std::time::Duration;

use axum::body::{Body, Bytes};
use axum::extract::Request;
use axum::Router;
use http_body_util::{BodyExt, LengthLimitError, Limited};
use hyper_util::rt::{TokioIo, TokioTimer};
use hyper_util::service::TowerToHyperService;
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::net::TcpListener;
use tokio::sync::{OwnedSemaphorePermit, Semaphore};
use tower::ServiceExt;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Limits {
    /// Open connections. More of them wait.
    pub connections: usize,
    pub body_bytes: usize,
    pub header_bytes: usize,
    /// Longest wait for the headers, for the body, and for a client that does
    /// not read its response.
    pub client_time: Duration,
}

impl Default for Limits {
    fn default() -> Self {
        Self {
            connections: 900,
            body_bytes: 1_000_000,
            header_bytes: 1 << 20,
            client_time: Duration::from_secs(10),
        }
    }
}

/// The connection of a request, among the request's extensions.
#[derive(Clone)]
pub struct Connection {
    pub client: SocketAddr,
    limits: Limits,
    next_request: Arc<AtomicBool>,
}

/// Answers requests until the listener is closed by dropping this future.
pub async fn serve(listener: TcpListener, router: Router, limits: Limits) {
    let places = Arc::new(Semaphore::new(limits.connections));
    loop {
        // Fails only if the semaphore is closed, and nothing closes it.
        let Ok(place) = places.clone().acquire_owned().await else {
            return;
        };
        let (stream, client) = match listener.accept().await {
            Ok(accepted) => accepted,
            Err(_) => {
                // Out of file descriptors, or the client left already.
                tokio::time::sleep(Duration::from_millis(100)).await;
                continue;
            }
        };
        let next_request = Arc::new(AtomicBool::new(true));
        let connection = Connection {
            client,
            limits,
            next_request: next_request.clone(),
        };
        let router = router.clone();
        let service = tower::service_fn(move |request: hyper::Request<_>| {
            let mut request = request.map(Body::new);
            request.extensions_mut().insert(connection.clone());
            let answer = router.clone().oneshot(request);
            async move { Ok::<_, Infallible>(answer.await.unwrap()) }
        });
        tokio::spawn(async move {
            let mut stream = tokio_io_timeout::TimeoutStream::new(stream);
            stream.set_write_timeout(Some(limits.client_time));
            let stream = LenientTarget {
                stream: Box::pin(stream),
                in_line: next_request,
                pending: Vec::new(),
                _place: place,
            };
            // A failed connection concerns only its client.
            let _ = hyper::server::conn::http1::Builder::new()
                .timer(TokioTimer::new())
                .header_read_timeout(limits.client_time)
                .max_buf_size(limits.header_bytes)
                .serve_connection(
                    TokioIo::new(stream),
                    TowerToHyperService::new(service),
                )
                .with_upgrades()
                .await;
        });
    }
}

/// Reads the whole body within the limits. The error is worded as in Go. Every
/// handler must call this, also for a request without a body, except one that
/// upgrades the connection: escaping would then change its frames.
pub async fn read_body(request: Request) -> Result<Bytes, String> {
    let connection = request.extensions().get::<Connection>().cloned();
    let limits = connection.as_ref().map(|c| c.limits).unwrap_or_default();
    let body = Limited::new(request.into_body(), limits.body_bytes).collect();
    match tokio::time::timeout(limits.client_time, body).await {
        Ok(Ok(body)) => {
            if let Some(connection) = connection {
                connection.next_request.store(true, Ordering::Release);
            }
            Ok(body.to_bytes())
        }
        Ok(Err(e)) if e.is::<LengthLimitError>() => {
            Err("http: request body too large".into())
        }
        Ok(Err(e)) => Err(e.to_string()),
        Err(_) => Err("i/o timeout".into()),
    }
}

/// Accepts request targets with characters that should be escaped.
///
/// The documented form `/tx_search?query="tx.height>5"` reaches the node with
/// the quotes and the comparison as they are, since `curl` does not escape them.
/// hyper refuses such a target, so they are escaped before it reads them.
// shortcut: a request sent before the previous one was read keeps its target
// as it is, and hyper refuses it if it has such characters.
struct LenientTarget<S> {
    stream: S,
    /// Whether the next bytes belong to a request line.
    in_line: Arc<AtomicBool>,
    /// Escaped bytes that did not fit into the reader's buffer.
    pending: Vec<u8>,
    /// Kept here because the stream outlives the HTTP connection when it
    /// becomes a WebSocket.
    _place: OwnedSemaphorePermit,
}

/// Copies `input` with the first line escaped. Returns whether the line ended.
fn escape_line(input: &[u8], out: &mut Vec<u8>) -> bool {
    for (at, &byte) in input.iter().enumerate() {
        match byte {
            b'\n' => {
                out.extend_from_slice(&input[at..]);
                return true;
            }
            b'"'
            | b'#'
            | b'<'
            | b'>'
            | b'\\'
            | b'^'
            | b'`'
            | b'{'
            | b'|'
            | b'}'
            | 0x80.. => {
                out.extend_from_slice(format!("%{byte:02X}").as_bytes());
            }
            _ => out.push(byte),
        }
    }
    false
}

impl<S: AsyncRead + Unpin> AsyncRead for LenientTarget<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        if self.pending.is_empty() {
            if !self.in_line.load(Ordering::Acquire) {
                return Pin::new(&mut self.stream).poll_read(cx, buf);
            }
            let mut raw = [0; 4096];
            let mut raw = ReadBuf::new(&mut raw);
            ready!(Pin::new(&mut self.stream).poll_read(cx, &mut raw))?;
            let mut escaped = Vec::with_capacity(raw.filled().len());
            if escape_line(raw.filled(), &mut escaped) {
                self.in_line.store(false, Ordering::Release);
            }
            self.pending = escaped;
        }
        let n = self.pending.len().min(buf.remaining());
        buf.put_slice(&self.pending[..n]);
        self.pending.drain(..n);
        Poll::Ready(Ok(()))
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for LenientTarget<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.stream).poll_write(cx, buf)
    }

    fn poll_flush(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_flush(cx)
    }

    fn poll_shutdown(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_shutdown(cx)
    }
}
