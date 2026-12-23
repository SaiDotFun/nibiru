//! Blocks from the node's own Unix socket. `bft/blockstream/server.go`
//! documents the protocol.

use crate::MAX_RUN;
use nibiru_search_codec::decode_block;
use nibiru_search_types::{BlockRecord, BlockSource, Error, Result};
use std::io::{ErrorKind, Read, Write};
use std::os::unix::net::UnixStream;
use std::path::PathBuf;
use std::time::{Duration, Instant};

/// Most encoded bytes one `fetch` returns, give or take the last block.
const MAX_RUN_BYTES: usize = 64 << 20;
const MAX_FRAME: usize = 1 << 30;
/// How long a node may take to send something it announced.
const TIMEOUT: Duration = Duration::from_secs(30);

/// Follows a node on the same host. A block is delivered as soon as the node
/// has saved the state after it, without waiting for the next block, because
/// the node checks its stored results before it sends them.
///
/// At the head, `latest` waits up to `patience` for a new block, so a caller
/// that loops on it needs no poll delay of its own.
pub struct StreamSource {
    path: PathBuf,
    chain_id: String,
    patience: Duration,
    connection: Option<Connection>,
    /// The last block returned. A new connection starts from its hash.
    last: Option<(u64, [u8; 32])>,
}

struct Connection {
    socket: UnixStream,
    buffer: Vec<u8>,
    /// Bytes of `buffer` already used.
    used: usize,
    latest: u64,
    /// Height of the next block frame. `None` until the node is told where to
    /// start.
    next: Option<u64>,
    /// A block that arrived while looking for a newer height.
    pending: Option<(BlockRecord, usize)>,
}

enum Frame {
    Latest(u64),
    Block(Box<BlockRecord>, usize),
}

impl StreamSource {
    pub fn new(
        path: impl Into<PathBuf>,
        chain_id: impl Into<String>,
        patience: Duration,
    ) -> Self {
        StreamSource {
            path: path.into(),
            chain_id: chain_id.into(),
            patience,
            connection: None,
            last: None,
        }
    }

    fn connect(&self) -> Result<Connection> {
        let socket = UnixStream::connect(&self.path)
            .and_then(|s| s.set_write_timeout(Some(TIMEOUT)).map(|()| s))
            .map_err(|e| {
                Error::Source(format!("{}: {e}", self.path.display()))
            })?;
        let mut connection = Connection {
            socket,
            buffer: Vec::new(),
            used: 0,
            latest: 0,
            next: None,
            pending: None,
        };
        match connection.frame(1, TIMEOUT)? {
            Some(Frame::Latest(height)) => connection.latest = height,
            _ => return Err(Error::Source("the node sent no height".into())),
        }
        Ok(connection)
    }

    /// A connection whose next block is `from`.
    fn at(&mut self, from: u64) -> Result<Connection> {
        let mut connection = match self.connection.take() {
            Some(c) if c.next == Some(from) => return Ok(c),
            Some(c) if c.next.is_none() => c,
            _ => self.connect()?,
        };
        let hash = match self.last {
            Some((height, hash)) if height + 1 == from => hex::encode(hash),
            _ => "-".into(),
        };
        let hello = format!("{} {} {hash}\n", self.chain_id, from - 1);
        connection.socket.write_all(hello.as_bytes()).map_err(io)?;
        connection.next = Some(from);
        Ok(connection)
    }

    fn check(&self, block: &BlockRecord, height: u64) -> Result<()> {
        if block.height != height || block.chain_id != self.chain_id {
            return Err(Error::Source(format!(
                "the node sent block {} of {} instead of {height}",
                block.height, block.chain_id
            )));
        }
        match self.last {
            Some((last, hash))
                if last + 1 == height && hash != block.parent_hash =>
            {
                Err(Error::Conflict(height))
            }
            _ => Ok(()),
        }
    }
}

impl BlockSource for StreamSource {
    /// The highest height the node has announced. A connection that is behind
    /// learns of later ones as it catches up.
    fn latest(&mut self) -> Result<u64> {
        let mut connection = match self.connection.take() {
            Some(c) if c.next.is_some() => c,
            // The node sends one height before it is told where to start.
            _ => self.connect()?,
        };
        if let Some(next) = connection.next {
            if connection.latest < next {
                if let Some(frame) = connection.frame(next, self.patience)? {
                    connection.keep(frame);
                }
            }
        }
        let latest = connection.latest;
        self.connection = Some(connection);
        Ok(latest)
    }

    /// Returns an empty run when `from` is not committed yet. A node that no
    /// longer has `from` gives `NotCovered`, which no retry can fix.
    fn fetch(&mut self, from: u64, max: usize) -> Result<Vec<BlockRecord>> {
        if from == 0 {
            return Err(Error::Source("heights start at 1".into()));
        }
        let mut run = Vec::new();
        if max == 0 {
            return Ok(run);
        }
        let mut connection = self.at(from)?;
        let mut bytes = 0;
        while run.len() < max.min(MAX_RUN) && bytes < MAX_RUN_BYTES {
            let height = from + run.len() as u64;
            let block = match connection.pending.take() {
                Some(block) => Ok(Some(block)),
                None => connection.block(
                    height,
                    if run.is_empty() {
                        self.patience
                    } else {
                        Duration::ZERO
                    },
                ),
            };
            match block.and_then(|b| {
                b.map(|b| self.check(&b.0, height).map(|()| b)).transpose()
            }) {
                Ok(Some((block, size))) => {
                    bytes += size;
                    connection.next = Some(height + 1);
                    self.last = Some((height, block.hash));
                    run.push(block);
                }
                Ok(None) => break,
                // The next call connects again and reports what remains wrong.
                Err(_) if !run.is_empty() => return Ok(run),
                Err(e) => return Err(e),
            }
        }
        self.connection = Some(connection);
        Ok(run)
    }
}

impl Connection {
    fn keep(&mut self, frame: Frame) {
        match frame {
            Frame::Latest(height) => self.latest = self.latest.max(height),
            Frame::Block(block, size) => self.pending = Some((*block, size)),
        }
    }

    /// The block at `height`, or `None` if the node does not announce it within
    /// `patience`.
    fn block(
        &mut self,
        height: u64,
        patience: Duration,
    ) -> Result<Option<(BlockRecord, usize)>> {
        let deadline = Instant::now() + patience;
        loop {
            let announced = height <= self.latest;
            let wait = if announced {
                TIMEOUT
            } else {
                deadline.saturating_duration_since(Instant::now())
            };
            match self.frame(height, wait)? {
                Some(frame) => self.keep(frame),
                None if announced => {
                    return Err(Error::Source(format!(
                        "no block {height} after {TIMEOUT:?}"
                    )))
                }
                None => return Ok(None),
            }
            if let Some(block) = self.pending.take() {
                return Ok(Some(block));
            }
        }
    }

    /// The next frame, or `None` if it is not complete within `wait`. Bytes
    /// that did arrive are kept. `next` is the height a refusal is about.
    fn frame(&mut self, next: u64, wait: Duration) -> Result<Option<Frame>> {
        let deadline = Instant::now() + wait;
        loop {
            let ready = &self.buffer[self.used..];
            let mut missing = 5usize.saturating_sub(ready.len());
            if missing == 0 {
                let size =
                    u32::from_be_bytes(ready[1..5].try_into().expect("4 bytes"))
                        as usize;
                if size > MAX_FRAME {
                    return Err(Error::Source(format!(
                        "a frame of {size} bytes"
                    )));
                }
                if let Some(payload) = ready[5..].get(..size) {
                    let frame = parse(ready[0], payload, next);
                    self.used += 5 + size;
                    return frame.map(Some);
                }
                missing = size + 5 - ready.len();
            }
            self.buffer.drain(..self.used);
            self.used = 0;
            if !self.fill(missing, deadline)? {
                return Ok(None);
            }
        }
    }

    /// Reads what is there, at least one byte. Returns `false` at the deadline.
    fn fill(&mut self, missing: usize, deadline: Instant) -> Result<bool> {
        let left = deadline.saturating_duration_since(Instant::now());
        self.socket.set_nonblocking(left.is_zero()).map_err(io)?;
        if !left.is_zero() {
            self.socket.set_read_timeout(Some(left)).map_err(io)?;
        }
        let start = self.buffer.len();
        // Grows with what arrives, not with the length a frame claims.
        self.buffer
            .resize(start + missing.clamp(1 << 16, 1 << 20), 0);
        let read = self.socket.read(&mut self.buffer[start..]);
        self.buffer.truncate(start + *read.as_ref().unwrap_or(&0));
        match read {
            Ok(0) => {
                Err(Error::Source("the node closed the block stream".into()))
            }
            Ok(_) => Ok(true),
            Err(e) if e.kind() == ErrorKind::Interrupted => Ok(true),
            Err(e)
                if matches!(
                    e.kind(),
                    ErrorKind::WouldBlock | ErrorKind::TimedOut
                ) =>
            {
                Ok(false)
            }
            Err(e) => Err(io(e)),
        }
    }
}

fn parse(kind: u8, payload: &[u8], next: u64) -> Result<Frame> {
    let height = || -> Result<u64> {
        let bytes = payload.try_into();
        bytes
            .map(u64::from_be_bytes)
            .map_err(|_| Error::Source("a height is not 8 bytes".into()))
    };
    match kind {
        b'L' => Ok(Frame::Latest(height()?)),
        b'B' => match decode_block(payload) {
            Ok(block) => Ok(Frame::Block(Box::new(block), payload.len())),
            Err(e) => Err(Error::Source(format!("block {next}: {e}"))),
        },
        b'P' => Err(Error::NotCovered {
            from: next,
            to: height()?.saturating_sub(1).max(next),
        }),
        b'C' => Err(Error::Conflict(height()?)),
        b'E' => {
            Err(Error::Source(String::from_utf8_lossy(payload).into_owned()))
        }
        _ => Err(Error::Source(format!("unknown frame type {kind}"))),
    }
}

fn io(e: std::io::Error) -> Error {
    Error::Source(format!("block stream: {e}"))
}

#[cfg(test)]
#[path = "stream_test.rs"]
mod tests;
