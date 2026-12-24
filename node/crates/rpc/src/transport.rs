//! HTTP connections with the limits of the Go node, for any Axum router.

use std::convert::Infallible;
use std::future::{pending, Future};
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
use tokio::sync::{oneshot, watch, OwnedSemaphorePermit, Semaphore};
use tokio::time::{sleep, Instant, Sleep};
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
    /// Longest wait for the next request on an open connection. Go uses its
    /// read time unless it has a setting for this.
    pub idle_time: Duration,
}

impl Default for Limits {
    fn default() -> Self {
        Self {
            connections: 900,
            body_bytes: 1_000_000,
            header_bytes: 1 << 20,
            client_time: Duration::from_secs(10),
            idle_time: Duration::from_secs(10),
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

#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
enum Stage {
    Open,
    /// Running requests finish, and no others start.
    Stopping,
    Closed,
}

/// Waits for a stage. Dropping the server is like [`Stage::Closed`].
async fn reached(mut stage: watch::Receiver<Stage>, wanted: Stage) {
    let _ = stage.wait_for(|now| *now >= wanted).await;
}

/// Answers requests until this future is dropped, which also closes every
/// connection.
pub async fn serve(listener: TcpListener, router: Router, limits: Limits) {
    serve_until(listener, router, limits, pending()).await
}

/// Answers requests until `stop` resolves, and returns once every connection is
/// closed, WebSockets included. Running requests get `client_time` to finish.
///
/// Work on a blocking thread cannot be stopped. If a handler left some behind,
/// it goes on after this returns.
pub async fn serve_until(
    listener: TcpListener,
    router: Router,
    limits: Limits,
    stop: impl Future<Output = ()>,
) {
    let places = Arc::new(Semaphore::new(limits.connections));
    let stage = watch::Sender::new(Stage::Open);
    tokio::select! {
        () = accept(listener, router, limits, &places, &stage) => {}
        () = stop => {}
    }
    // A connection holds its place until its stream is gone.
    let all = u32::try_from(limits.connections).unwrap_or(u32::MAX);
    for next in [Stage::Stopping, Stage::Closed] {
        stage.send_replace(next);
        let gone = places.acquire_many(all);
        if tokio::time::timeout(limits.client_time, gone).await.is_ok() {
            return;
        }
    }
}

async fn accept(
    listener: TcpListener,
    router: Router,
    limits: Limits,
    places: &Arc<Semaphore>,
    stage: &watch::Sender<Stage>,
) {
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
        let in_head = Arc::new(AtomicBool::new(true));
        let connection = Connection {
            client,
            limits,
            next_request: next_request.clone(),
        };
        let router = router.clone();
        let head_ended = in_head.clone();
        let service = tower::service_fn(move |request: hyper::Request<_>| {
            head_ended.store(false, Ordering::Release);
            let mut request = request.map(Body::new);
            request.extensions_mut().insert(connection.clone());
            let answer = router.clone().oneshot(request);
            async move { Ok::<_, Infallible>(answer.await.unwrap()) }
        });
        let stage = stage.subscribe();
        let (http, http_ended) = oneshot::channel::<()>();
        let closing = stage.clone();
        let closed = async move {
            // A WebSocket outlives the HTTP connection, and has no request that
            // could finish.
            let upgraded = async {
                let _ = http_ended.await;
                reached(closing.clone(), Stage::Stopping).await
            };
            tokio::select! {
                () = upgraded => {}
                () = reached(closing.clone(), Stage::Closed) => {}
            }
        };
        tokio::spawn(async move {
            // Dropped with this task.
            let _http = http;
            let mut stream = tokio_io_timeout::TimeoutStream::new(stream);
            stream.set_write_timeout(Some(limits.client_time));
            let stream = LenientTarget {
                stream: Box::pin(stream),
                in_line: next_request,
                in_head,
                head_time: limits.client_time,
                head_end: Box::pin(sleep(limits.client_time)),
                closed: Some(Box::pin(closed)),
                pending: Vec::new(),
                _place: place,
            };
            let connection = hyper::server::conn::http1::Builder::new()
                .timer(TokioTimer::new())
                // Starts with the previous response. The stream limits the time
                // from the first byte of the headers.
                .header_read_timeout(limits.idle_time.max(limits.client_time))
                .max_buf_size(limits.header_bytes)
                .serve_connection(
                    TokioIo::new(stream),
                    TowerToHyperService::new(service),
                )
                .with_upgrades();
            let mut connection = std::pin::pin!(connection);
            // A failed connection concerns only its client.
            tokio::select! {
                _ = connection.as_mut() => return,
                () = reached(stage.clone(), Stage::Stopping) => {}
            }
            connection.as_mut().graceful_shutdown();
            tokio::select! {
                _ = connection => {}
                () = reached(stage, Stage::Closed) => {}
            }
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

/// The stream of a connection. It ends the connection when the server closes or
/// the headers take too long, and it accepts request targets with characters
/// that should be escaped.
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
    /// Whether the headers of a request have begun and not ended. True from the
    /// start, so that a new connection has no idle time.
    in_head: Arc<AtomicBool>,
    head_time: Duration,
    head_end: Pin<Box<Sleep>>,
    /// `None` once the server has closed the connection.
    closed: Option<Pin<Box<dyn Future<Output = ()> + Send>>>,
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

impl<S: AsyncRead + Unpin> LenientTarget<S> {
    fn read(
        &mut self,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let open = match &mut self.closed {
            Some(closed) => closed.as_mut().poll(cx).is_pending(),
            None => false,
        };
        if !open {
            self.closed = None;
            return Poll::Ready(Err(io::ErrorKind::ConnectionAborted.into()));
        }
        let read = Pin::new(&mut self.stream).poll_read(cx, buf);
        if read.is_pending()
            && self.in_head.load(Ordering::Acquire)
            && self.head_end.as_mut().poll(cx).is_ready()
        {
            return Poll::Ready(Err(io::ErrorKind::TimedOut.into()));
        }
        read
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for LenientTarget<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        if self.pending.is_empty() {
            if !self.in_line.load(Ordering::Acquire) {
                return self.read(cx, buf);
            }
            let mut raw = [0; 4096];
            let mut raw = ReadBuf::new(&mut raw);
            ready!(self.read(cx, &mut raw))?;
            if !self.in_head.swap(true, Ordering::AcqRel) {
                let end = Instant::now() + self.head_time;
                self.head_end.as_mut().reset(end);
            }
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

#[cfg(test)]
#[path = "transport_test.rs"]
mod tests;
