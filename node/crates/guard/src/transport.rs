//! HTTP connections of clients, with the four timeouts of the config.

use std::convert::Infallible;
use std::future::Future;
use std::io;
use std::net::SocketAddr;
use std::pin::{pin, Pin};
use std::sync::atomic::{AtomicBool, Ordering::*};
use std::sync::{Arc, Mutex};
use std::task::{ready, Context, Poll};
use std::time::{Duration, Instant};

use axum::body::Body;
use axum::response::Response;
use axum::Router;
use bytes::Bytes;
use http_body_util::{BodyExt, LengthLimitError, Limited};
use hyper::body::{Body as _, Incoming};
use hyper::{header, Method, StatusCode, Version};
use hyper_util::rt::{TokioIo, TokioTimer};
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::{mpsc, watch};
use tokio::time::Sleep;
use tower::ServiceExt;

use crate::config::Server;

#[derive(Clone, Copy, Debug)]
pub struct Timeouts {
    /// For the line and the headers of a request.
    pub head: Duration,
    /// For the head and the body.
    pub read: Duration,
    /// From the head of the request to the end of the answer. Zero is no
    /// limit.
    pub write: Duration,
    /// Between two requests.
    pub idle: Duration,
}

impl Timeouts {
    pub fn new(config: &Server) -> Self {
        Self {
            head: config.read_header_timeout,
            read: config.read_timeout,
            write: config.write_timeout,
            idle: config.idle_timeout,
        }
    }
}

/// Tells connections to finish, and knows when all of them are done.
#[derive(Clone)]
pub struct Stop {
    pub now: watch::Receiver<bool>,
    /// The last clone is dropped with the last connection.
    #[allow(dead_code)]
    pub open: mpsc::Sender<()>,
}

impl Stop {
    /// Returns when it is time to stop.
    pub async fn wait(&mut self) {
        // An error means that the sender is gone, so the proxy is too.
        let _ = self.now.wait_for(|stop| *stop).await;
    }
}

/// Listens like Go does: clients that vanish are noticed within minutes.
pub fn listen(address: SocketAddr) -> io::Result<TcpListener> {
    use socket2::{Domain, Protocol, Socket, TcpKeepalive, Type};
    let socket = Socket::new(
        Domain::for_address(address),
        Type::STREAM,
        Some(Protocol::TCP),
    )?;
    socket.set_reuse_address(true)?;
    socket.set_nonblocking(true)?;
    // Accepted connections inherit these.
    socket.set_tcp_nodelay(true)?;
    socket.set_tcp_keepalive(
        &TcpKeepalive::new()
            .with_time(Duration::from_secs(15))
            .with_interval(Duration::from_secs(15)),
    )?;
    socket.bind(&address.into())?;
    socket.listen(4096)?;
    TcpListener::from_std(socket.into())
}

/// Waits for the next connection. Errors concern one client, or pass.
pub async fn accept(listener: &TcpListener) -> (TcpStream, SocketAddr) {
    loop {
        match listener.accept().await {
            Ok(accepted) => return accepted,
            // Out of file descriptors, or the client left already.
            Err(_) => tokio::time::sleep(Duration::from_millis(50)).await,
        }
    }
}

/// The connection of a request, among the request's extensions.
#[derive(Clone)]
pub struct Client {
    pub address: SocketAddr,
    timeouts: Timeouts,
    phase: Arc<Phase>,
    /// When the head of the request was complete.
    pub since: Instant,
}

/// What the client is expected to send now, and when it must be done.
struct Phase {
    /// The next bytes are a request line.
    at_line: AtomicBool,
    /// A head has begun and is not complete.
    in_head: AtomicBool,
    write_until: Mutex<Option<Instant>>,
}

pub enum BadBody {
    TooLarge,
    /// The client stopped sending.
    Broken,
}

impl Client {
    /// Reads the whole body.
    pub async fn read(&self, body: Body, max: usize) -> Result<Bytes, BadBody> {
        if body.is_end_stream() {
            return Ok(Bytes::new());
        }
        if body.size_hint().lower() > max as u64 {
            return Err(BadBody::TooLarge);
        }
        let body = Limited::new(body, max).collect();
        let until = self.since + self.timeouts.read;
        match tokio::time::timeout_at(until.into(), body).await {
            Ok(Ok(body)) => {
                self.phase.at_line.store(true, Release);
                Ok(body.to_bytes())
            }
            Ok(Err(e)) if e.is::<LengthLimitError>() => Err(BadBody::TooLarge),
            Ok(Err(_)) | Err(_) => Err(BadBody::Broken),
        }
    }

    /// The connection becomes a WebSocket, and has other limits then.
    pub fn upgrade(&self) {
        self.phase.at_line.store(false, Release);
        *self.phase.write_until.lock().unwrap() = None;
    }
}

/// Answers requests until the proxy stops.
pub async fn serve(
    listener: TcpListener,
    router: Router,
    timeouts: Timeouts,
    mut stop: Stop,
) {
    loop {
        let (stream, address) = tokio::select! {
            accepted = accept(&listener) => accepted,
            _ = stop.wait() => return,
        };
        let connection =
            connection(stream, address, router.clone(), timeouts, stop.clone());
        tokio::spawn(connection);
    }
}

async fn connection(
    stream: TcpStream,
    address: SocketAddr,
    router: Router,
    timeouts: Timeouts,
    mut stop: Stop,
) {
    let phase = Arc::new(Phase {
        at_line: AtomicBool::new(true),
        in_head: AtomicBool::new(true),
        write_until: Mutex::default(),
    });
    let stream = Stream {
        inner: stream,
        head: timeouts.head,
        head_timer: Some(Box::pin(tokio::time::sleep(timeouts.head))),
        write_timer: None,
        pending: Vec::new(),
        phase: phase.clone(),
    };
    let service =
        hyper::service::service_fn(move |request: hyper::Request<Incoming>| {
            phase.in_head.store(false, Release);
            if request.body().is_end_stream() {
                phase.at_line.store(true, Release);
            }
            let since = Instant::now();
            let until =
                (!timeouts.write.is_zero()).then(|| since + timeouts.write);
            *phase.write_until.lock().unwrap() = until;
            let mut request = request.map(Body::new);
            let special = without_router(&request);
            request.extensions_mut().insert(Client {
                address,
                timeouts,
                phase: phase.clone(),
                since,
            });
            let answer = router.clone().oneshot(request);
            async move {
                if let Some(answer) = special {
                    return Ok(answer);
                }
                match answer.await {
                    Ok(answer) => Ok::<_, Infallible>(answer),
                    Err(never) => match never {},
                }
            }
        });
    let mut connection = pin!(hyper::server::conn::http1::Builder::new()
        .timer(TokioTimer::new())
        // Counts from the end of the answer before.
        .header_read_timeout(timeouts.idle + timeouts.head)
        .title_case_headers(true)
        .serve_connection(TokioIo::new(stream), service)
        .with_upgrades());
    // A failed connection concerns only its client.
    tokio::select! {
        _ = connection.as_mut() => return,
        _ = stop.wait() => connection.as_mut().graceful_shutdown(),
    }
    let _ = connection.await;
}

/// Answers what Go's server does not hand on, and hyper does.
fn without_router(request: &hyper::Request<Body>) -> Option<Response> {
    let (method, uri) = (request.method(), request.uri());
    let hosts = request.headers().get_all(header::HOST).iter().count();
    let why = if hosts == 0 && request.version() == Version::HTTP_11 {
        "400 Bad Request: missing required Host header"
    } else if hosts > 1 {
        "400 Bad Request: too many Host headers"
    } else if uri.scheme().is_none()
        && uri.authority().is_some()
        && method != Method::CONNECT
    {
        "400 Bad Request"
    } else if method == Method::OPTIONS && uri.path() == "*" {
        // About the server, and not about anything that the node has.
        return Some(crate::http::empty(StatusCode::OK));
    } else {
        return None;
    };
    Some(crate::http::error(StatusCode::BAD_REQUEST, why))
}

/// Ends slow connections, and accepts request targets with characters that
/// should be escaped.
///
/// The documented form `/tx_search?query="tx.height>5"` reaches the node with
/// the quotes and the comparison as they are, since `curl` does not escape
/// them. hyper refuses such a target, so they are escaped before it reads them.
// shortcut: a request sent before the previous one was read keeps its target
// as it is, and hyper refuses it if it has such characters.
struct Stream {
    inner: TcpStream,
    head: Duration,
    head_timer: Option<Pin<Box<Sleep>>>,
    write_timer: Option<Pin<Box<Sleep>>>,
    /// Escaped bytes that did not fit into the reader's buffer.
    pending: Vec<u8>,
    phase: Arc<Phase>,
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

fn late() -> io::Error {
    io::ErrorKind::TimedOut.into()
}

impl AsyncRead for Stream {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let this = &mut *self;
        if this.pending.is_empty() {
            if !this.phase.in_head.load(Acquire) {
                this.head_timer = None;
            }
            if let Some(timer) = &mut this.head_timer {
                if timer.as_mut().poll(cx).is_ready() {
                    return Poll::Ready(Err(late()));
                }
            }
            if !this.phase.at_line.load(Acquire) {
                return Pin::new(&mut this.inner).poll_read(cx, buf);
            }
            let mut raw = [0; 4096];
            let mut raw = ReadBuf::new(&mut raw);
            ready!(Pin::new(&mut this.inner).poll_read(cx, &mut raw))?;
            if raw.filled().is_empty() {
                return Poll::Ready(Ok(()));
            }
            if this.head_timer.is_none() {
                this.phase.in_head.store(true, Release);
                this.head_timer = Some(Box::pin(tokio::time::sleep(this.head)));
            }
            if escape_line(raw.filled(), &mut this.pending) {
                this.phase.at_line.store(false, Release);
            }
        }
        let n = this.pending.len().min(buf.remaining());
        buf.put_slice(&this.pending[..n]);
        this.pending.drain(..n);
        Poll::Ready(Ok(()))
    }
}

impl Stream {
    /// Turns a write that waits too long into an error.
    fn limit<T>(
        &mut self,
        cx: &mut Context<'_>,
        result: Poll<io::Result<T>>,
    ) -> Poll<io::Result<T>> {
        if result.is_ready() {
            self.write_timer = None;
            return result;
        }
        let until = *self.phase.write_until.lock().unwrap();
        let Some(until) = until else {
            return result;
        };
        let timer = self.write_timer.get_or_insert_with(|| {
            Box::pin(tokio::time::sleep_until(until.into()))
        });
        ready!(timer.as_mut().poll(cx));
        Poll::Ready(Err(late()))
    }
}

impl AsyncWrite for Stream {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        let result = Pin::new(&mut self.inner).poll_write(cx, buf);
        self.limit(cx, result)
    }

    fn poll_write_vectored(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        bufs: &[io::IoSlice<'_>],
    ) -> Poll<io::Result<usize>> {
        let result = Pin::new(&mut self.inner).poll_write_vectored(cx, bufs);
        self.limit(cx, result)
    }

    fn is_write_vectored(&self) -> bool {
        self.inner.is_write_vectored()
    }

    fn poll_flush(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}
