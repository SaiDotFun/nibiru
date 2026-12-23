//! Accepts request targets with characters that should be escaped.
//!
//! The documented form `/tx_search?query="tx.height>5"` reaches the Go node
//! with the quotes and the comparison as they are, since `curl` does not escape
//! them. hyper refuses such a target, so they are escaped before it reads them.

use std::future::Future;
use std::io::{self, IoSlice};
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::task::{ready, Context, Poll};
use std::time::Duration;

use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::time::{sleep, Sleep};

/// Tells the stream that the next bytes start a request.
#[derive(Clone)]
pub struct NextRequest(Arc<Flags>);

struct Flags {
    /// Whether the stream is inside a request line.
    in_line: AtomicBool,
    /// Whether the next write starts a reply.
    new_reply: AtomicBool,
}

impl NextRequest {
    /// Call when the current request has been read completely.
    // shortcut: a request sent before the previous one was read keeps its
    // target as it is, and hyper refuses it if it has such characters.
    pub fn expect(&self) {
        self.0.in_line.store(true, Ordering::Release);
        self.0.new_reply.store(true, Ordering::Release);
    }
}

pub struct LenientTarget<S> {
    stream: S,
    next: NextRequest,
    /// Time for one whole reply, however steadily the client reads.
    reply_time: Duration,
    /// Ends the reply that is being sent. A client that sends its next request
    /// meanwhile gets this time once more, but not again: hyper reads no
    /// further until the reply is sent.
    deadline: Option<Pin<Box<Sleep>>>,
    /// Escaped bytes that did not fit into the reader's buffer.
    pending: Vec<u8>,
}

impl<S> LenientTarget<S> {
    pub fn new(stream: S, reply_time: Duration) -> (Self, NextRequest) {
        let flags = Flags {
            in_line: true.into(),
            new_reply: true.into(),
        };
        let next = NextRequest(Arc::new(flags));
        let target = LenientTarget {
            stream,
            next: next.clone(),
            reply_time,
            deadline: None,
            pending: Vec::new(),
        };
        (target, next)
    }

    /// Fails when the current reply has taken too long.
    fn in_time(&mut self, cx: &mut Context<'_>) -> io::Result<()> {
        if self.next.0.new_reply.swap(false, Ordering::AcqRel) {
            self.deadline = None;
        }
        let time = self.reply_time;
        let deadline =
            self.deadline.get_or_insert_with(|| Box::pin(sleep(time)));
        match deadline.as_mut().poll(cx) {
            Poll::Ready(()) => Err(io::ErrorKind::TimedOut.into()),
            Poll::Pending => Ok(()),
        }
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
            if !self.next.0.in_line.load(Ordering::Acquire) {
                return Pin::new(&mut self.stream).poll_read(cx, buf);
            }
            let mut raw = [0; 4096];
            let mut raw = ReadBuf::new(&mut raw);
            ready!(Pin::new(&mut self.stream).poll_read(cx, &mut raw))?;
            if escape_line(raw.filled(), &mut self.pending) {
                self.next.0.in_line.store(false, Ordering::Release);
                self.next.0.new_reply.store(true, Ordering::Release);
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
        self.in_time(cx)?;
        Pin::new(&mut self.stream).poll_write(cx, buf)
    }

    // Without this hyper copies a reply into a buffer of its own, and the reply
    // would no longer count against the limit while it is sent.
    fn poll_write_vectored(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        bufs: &[IoSlice<'_>],
    ) -> Poll<io::Result<usize>> {
        self.in_time(cx)?;
        Pin::new(&mut self.stream).poll_write_vectored(cx, bufs)
    }

    fn is_write_vectored(&self) -> bool {
        self.stream.is_write_vectored()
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
