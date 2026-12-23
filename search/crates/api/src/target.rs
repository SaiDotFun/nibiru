//! Accepts request targets with characters that should be escaped.
//!
//! The documented form `/tx_search?query="tx.height>5"` reaches the Go node
//! with the quotes and the comparison as they are, since `curl` does not escape
//! them. hyper refuses such a target, so they are escaped before it reads them.

use std::io;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::task::{ready, Context, Poll};

use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};

/// Tells the stream that the next bytes start a request.
#[derive(Clone)]
pub struct NextRequest(Arc<AtomicBool>);

impl NextRequest {
    /// Call when the current request has been read completely.
    // shortcut: a request sent before the previous one was read keeps its
    // target as it is, and hyper refuses it if it has such characters.
    pub fn expect(&self) {
        self.0.store(true, Ordering::Release);
    }
}

pub struct LenientTarget<S> {
    stream: S,
    /// Whether the stream is inside a request line.
    in_line: NextRequest,
    /// Escaped bytes that did not fit into the reader's buffer.
    pending: Vec<u8>,
}

impl<S> LenientTarget<S> {
    pub fn new(stream: S) -> (Self, NextRequest) {
        let next = NextRequest(Arc::new(AtomicBool::new(true)));
        (LenientTarget { stream, in_line: next.clone(), pending: Vec::new() }, next)
    }
}

/// Copies `input` with the first line escaped. Returns whether the line ended.
fn escape_line(input: &[u8], out: &mut Vec<u8>) -> bool {
    for (at, &byte) in input.iter().enumerate() {
        match byte {
            b'\n' => {
                out.extend_from_slice(&input[at..]);
                return true;
            }
            b'"' | b'#' | b'<' | b'>' | b'\\' | b'^' | b'`' | b'{' | b'|' | b'}' | 0x80.. => {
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
            if !self.in_line.0.load(Ordering::Acquire) {
                return Pin::new(&mut self.stream).poll_read(cx, buf);
            }
            let mut raw = [0; 4096];
            let mut raw = ReadBuf::new(&mut raw);
            ready!(Pin::new(&mut self.stream).poll_read(cx, &mut raw))?;
            if escape_line(raw.filled(), &mut self.pending) {
                self.in_line.0.store(false, Ordering::Release);
            }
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

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.stream).poll_shutdown(cx)
    }
}
