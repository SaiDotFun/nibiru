//! One stream shared by many channels, after `bft/p2p/conn/connection.go`.
//!
//! Messages are cut into packets. The channel that has sent the least for its
//! priority goes next, so a large block part cannot hold up votes.

use std::future::Future;
use std::io;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering::Relaxed};
use std::sync::Arc;
use std::time::Duration;

use bytes::{Bytes, BytesMut};
use nibiru_bft_crypto::framing;
use nibiru_bft_proto::p2p::{
    packet::Sum, Packet, PacketMsg, PacketPing, PacketPong,
};
use prost::Message;
use tokio::io::{AsyncRead, AsyncWrite, AsyncWriteExt, BufReader};
use tokio::sync::{mpsc, Notify};
use tokio::task::JoinSet;
use tokio::time::{
    interval_at, sleep_until, timeout, Instant, MissedTickBehavior,
};
use tokio_util::sync::CancellationToken;

use crate::flow::{FlowStatus, Monitor};
use crate::Error;

const SEND_TIMEOUT: Duration = Duration::from_secs(10);
const STATS_INTERVAL: Duration = Duration::from_secs(2);
const PACKETS_PER_BATCH: usize = 10;
const WRITE_BUFFER: usize = 64 * 1024;

#[derive(Clone, Debug)]
pub struct ConnConfig {
    /// Bytes per second. Zero means no limit.
    pub send_rate: u64,
    pub recv_rate: u64,
    /// Peers must use the same value: a larger packet ends the connection.
    pub max_packet_payload: usize,
    /// Longest time a queued message waits for others to share its write.
    pub flush_throttle: Duration,
    pub ping_interval: Duration,
    pub pong_timeout: Duration,
}

impl Default for ConnConfig {
    /// The defaults of `config.toml`.
    fn default() -> Self {
        Self {
            send_rate: 5_120_000,
            recv_rate: 5_120_000,
            max_packet_payload: 1024,
            flush_throttle: Duration::from_millis(100),
            ping_interval: Duration::from_secs(60),
            pong_timeout: Duration::from_secs(45),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChannelDescriptor {
    pub id: u8,
    /// Share of the connection relative to other channels. At least 1.
    pub priority: u32,
    /// Messages that may wait to be sent.
    pub send_queue: usize,
    /// Largest message accepted from the peer, in bytes.
    pub max_message: usize,
}

impl ChannelDescriptor {
    pub const fn new(id: u8, priority: u32) -> Self {
        Self {
            id,
            priority,
            send_queue: 1,
            max_message: 22_020_096,
        }
    }
}

#[derive(Clone, Debug)]
pub struct ConnStatus {
    pub send: FlowStatus,
    pub recv: FlowStatus,
    pub channels: Vec<ChannelStatus>,
}

#[derive(Clone, Debug)]
pub struct ChannelStatus {
    pub id: u8,
    pub priority: u32,
    pub queue_capacity: usize,
    /// Messages waiting or partly sent.
    pub queue_size: usize,
    /// Bytes sent, decaying by a fifth every two seconds.
    pub recently_sent: u64,
}

/// The sending side of a connection. Clones share it.
#[derive(Clone)]
pub struct Conn(Arc<Shared>);

struct Shared {
    channels: Vec<Channel>,
    config: ConnConfig,
    max_packet: usize,
    wake: Notify,
    pong_due: Notify,
    pong_seen: Notify,
    draining: CancellationToken,
    closed: CancellationToken,
    sent: Monitor,
    received: Monitor,
}

struct Channel {
    desc: ChannelDescriptor,
    queue: mpsc::Sender<Bytes>,
    /// A message has left the queue but not all its packets are written.
    sending: AtomicBool,
    recently_sent: AtomicU64,
}

/// The queues' other ends, consumed by [`Driver::run`].
pub struct Driver {
    conn: Conn,
    queues: Vec<mpsc::Receiver<Bytes>>,
}

impl Conn {
    pub fn new(
        descs: &[ChannelDescriptor],
        config: ConnConfig,
    ) -> (Self, Driver) {
        let (channels, queues) = descs
            .iter()
            .map(|desc| {
                let (queue, rx) = mpsc::channel(desc.send_queue.max(1));
                let channel = Channel {
                    desc: desc.clone(),
                    queue,
                    sending: AtomicBool::new(false),
                    recently_sent: AtomicU64::new(0),
                };
                (channel, rx)
            })
            .unzip();
        // Go measures the limit on channel 1, so IDs above 127 lose a byte.
        let max_packet =
            packet(1, true, vec![0; config.max_packet_payload].into())
                .encoded_len();
        let conn = Self(Arc::new(Shared {
            channels,
            config,
            max_packet,
            wake: Notify::new(),
            pong_due: Notify::new(),
            pong_seen: Notify::new(),
            draining: CancellationToken::new(),
            closed: CancellationToken::new(),
            sent: Monitor::new(),
            received: Monitor::new(),
        }));
        (conn.clone(), Driver { conn, queues })
    }

    fn open_channel(&self, id: u8) -> Option<&Channel> {
        if self.0.draining.is_cancelled() || self.0.closed.is_cancelled() {
            return None;
        }
        self.0.channels.iter().find(|c| c.desc.id == id)
    }

    /// Queues a message, waiting up to ten seconds for room. Returns false if
    /// it was not queued.
    pub async fn send(&self, channel: u8, msg: Bytes) -> bool {
        let Some(ch) = self.open_channel(channel) else {
            return false;
        };
        let queued = tokio::select! {
            r = timeout(SEND_TIMEOUT, ch.queue.send(msg)) => matches!(r, Ok(Ok(()))),
            _ = self.0.closed.cancelled() => false,
        };
        if queued {
            self.0.wake.notify_one();
        }
        queued
    }

    /// Queues a message if there is room now.
    pub fn try_send(&self, channel: u8, msg: Bytes) -> bool {
        let queued = self
            .open_channel(channel)
            .is_some_and(|c| c.queue.try_send(msg).is_ok());
        if queued {
            self.0.wake.notify_one();
        }
        queued
    }

    /// Whether the channel has nothing left to send. Only a hint.
    pub fn can_send(&self, channel: u8) -> bool {
        self.open_channel(channel)
            .is_some_and(|c| c.queue_size() == 0)
    }

    /// Ends the connection and drops queued messages.
    pub fn close(&self) {
        self.0.closed.cancel();
    }

    /// Sends what is queued, then ends the connection.
    pub fn drain(&self) {
        self.0.draining.cancel();
    }

    pub async fn closed(&self) {
        self.0.closed.cancelled().await;
    }

    pub fn is_closed(&self) -> bool {
        self.0.closed.is_cancelled()
    }

    pub fn status(&self) -> ConnStatus {
        let channels = self.0.channels.iter().map(|c| ChannelStatus {
            id: c.desc.id,
            priority: c.desc.priority,
            queue_capacity: c.queue.max_capacity(),
            queue_size: c.queue_size(),
            recently_sent: c.recently_sent.load(Relaxed),
        });
        ConnStatus {
            send: self.0.sent.status(),
            recv: self.0.received.status(),
            channels: channels.collect(),
        }
    }
}

impl Channel {
    fn queue_size(&self) -> usize {
        let waiting = self.queue.max_capacity() - self.queue.capacity();
        waiting + usize::from(self.sending.load(Relaxed))
    }
}

impl Driver {
    /// Runs the connection until it fails, the peer leaves, or [`Conn::close`]
    /// or [`Conn::drain`] ends it, which returns `Ok`. `on_receive` gets each
    /// whole message; nothing more is read until its future finishes.
    pub async fn run<R, W, F, Fut>(
        self,
        reader: R,
        writer: W,
        on_receive: F,
    ) -> Result<(), Error>
    where
        R: AsyncRead + Unpin + Send + 'static,
        W: AsyncWrite + Unpin + Send + 'static,
        F: FnMut(u8, Bytes) -> Fut + Send + 'static,
        Fut: Future<Output = Result<(), Error>> + Send + 'static,
    {
        let conn = self.conn.clone();
        // Tasks of their own, so a panic in a reactor only ends this peer.
        let mut tasks = JoinSet::new();
        tasks.spawn(Sender::new(self.conn.clone(), self.queues, writer).run());
        tasks.spawn(receive(self.conn, reader, on_receive));
        let result = tokio::select! {
            biased;
            _ = conn.closed() => Ok(()),
            Some(done) = tasks.join_next() => done
                .unwrap_or_else(|e| Err(Error::Protocol(format!("connection task: {e}")))),
        };
        conn.close();
        tasks.shutdown().await;
        result
    }
}

struct Sender<W> {
    conn: Conn,
    queues: Vec<mpsc::Receiver<Bytes>>,
    /// The rest of the message each channel is sending.
    current: Vec<Option<Bytes>>,
    writer: W,
    out: BytesMut,
    flush_at: Option<Instant>,
}

impl<W: AsyncWrite + Unpin> Sender<W> {
    fn new(conn: Conn, queues: Vec<mpsc::Receiver<Bytes>>, writer: W) -> Self {
        let current = vec![None; queues.len()];
        Self {
            conn,
            queues,
            current,
            writer,
            out: BytesMut::new(),
            flush_at: None,
        }
    }

    async fn run(mut self) -> Result<(), Error> {
        let conn = self.conn.clone();
        let shared = &conn.0;
        let every = |period| {
            let mut timer = interval_at(Instant::now() + period, period);
            timer.set_missed_tick_behavior(MissedTickBehavior::Delay);
            timer
        };
        let mut ping = every(shared.config.ping_interval);
        let mut stats = every(STATS_INTERVAL);
        let mut pong_deadline = None;
        loop {
            tokio::select! {
                _ = shared.wake.notified() => {
                    if self.send_batch().await? {
                        shared.wake.notify_one();
                    }
                }
                _ = at(self.flush_at) => self.flush().await?,
                _ = shared.pong_due.notified() => {
                    self.put(Sum::PacketPong(PacketPong {}));
                    self.flush().await?;
                }
                _ = ping.tick() => {
                    self.put(Sum::PacketPing(PacketPing {}));
                    self.flush().await?;
                    pong_deadline = Some(Instant::now() + shared.config.pong_timeout);
                }
                _ = shared.pong_seen.notified() => pong_deadline = None,
                _ = at(pong_deadline) => return Err(Error::Timeout("pong")),
                _ = stats.tick() => {
                    for c in &shared.channels {
                        c.recently_sent.store(c.recently_sent.load(Relaxed) * 4 / 5, Relaxed);
                    }
                }
                _ = shared.draining.cancelled() => {
                    while self.send_batch().await? {}
                    self.flush().await?;
                    self.writer.shutdown().await?;
                    return Ok(());
                }
            }
        }
    }

    /// Writes up to ten packets. Returns whether there may be more.
    async fn send_batch(&mut self) -> Result<bool, Error> {
        let conn = self.conn.clone();
        conn.0.sent.wait(conn.0.config.send_rate).await;
        let mut more = true;
        for _ in 0..PACKETS_PER_BATCH {
            let Some(i) = self.next_channel() else {
                more = false;
                break;
            };
            let Some(mut msg) = self.current[i].take() else {
                continue;
            };
            let channel = &conn.0.channels[i];
            let data =
                msg.split_to(msg.len().min(conn.0.config.max_packet_payload));
            let eof = msg.is_empty();
            if !eof {
                self.current[i] = Some(msg);
            }
            channel.sending.store(!eof, Relaxed);
            let sum = Sum::PacketMsg(PacketMsg {
                channel_id: channel.desc.id.into(),
                eof,
                data,
            });
            let n = self.put(sum);
            channel.recently_sent.fetch_add(n as u64, Relaxed);
        }
        if self.out.len() >= WRITE_BUFFER {
            self.flush().await?;
        } else if !self.out.is_empty() && self.flush_at.is_none() {
            self.flush_at = Some(Instant::now() + conn.0.config.flush_throttle);
        }
        Ok(more)
    }

    /// The channel with something to send that has sent the least for its
    /// priority.
    fn next_channel(&mut self) -> Option<usize> {
        let mut best: Option<(f64, usize)> = None;
        for (i, channel) in self.conn.0.channels.iter().enumerate() {
            if self.current[i].is_none() {
                let Ok(msg) = self.queues[i].try_recv() else {
                    continue;
                };
                channel.sending.store(true, Relaxed);
                self.current[i] = Some(msg);
            }
            let sent = channel.recently_sent.load(Relaxed) as f64;
            let ratio = sent / f64::from(channel.desc.priority.max(1));
            if best.is_none_or(|(least, _)| ratio < least) {
                best = Some((ratio, i));
            }
        }
        best.map(|(_, i)| i)
    }

    fn put(&mut self, sum: Sum) -> usize {
        let packet = Packet { sum: Some(sum) };
        let before = self.out.len();
        self.out
            .extend_from_slice(&packet.encode_length_delimited_to_vec());
        let n = self.out.len() - before;
        self.conn.0.sent.add(n);
        n
    }

    /// A peer that takes nothing for as long as a pong may take is gone.
    async fn flush(&mut self) -> Result<(), Error> {
        self.flush_at = None;
        let write = async {
            self.writer.write_all(&self.out).await?;
            self.writer.flush().await
        };
        timeout(self.conn.0.config.pong_timeout, write)
            .await
            .map_err(|_| Error::Timeout("write"))??;
        self.out.clear();
        Ok(())
    }
}

async fn at(deadline: Option<Instant>) {
    match deadline {
        Some(t) => sleep_until(t).await,
        None => std::future::pending().await,
    }
}

fn packet(id: u8, eof: bool, data: Bytes) -> Packet {
    Packet {
        sum: Some(Sum::PacketMsg(PacketMsg {
            channel_id: id.into(),
            eof,
            data,
        })),
    }
}

async fn receive<R, F, Fut>(
    conn: Conn,
    reader: R,
    mut on_receive: F,
) -> Result<(), Error>
where
    R: AsyncRead + Unpin,
    F: FnMut(u8, Bytes) -> Fut,
    Fut: Future<Output = Result<(), Error>>,
{
    let shared = &conn.0;
    let mut reader = BufReader::new(reader);
    let mut partial = vec![BytesMut::new(); shared.channels.len()];
    loop {
        shared.received.wait(shared.config.recv_rate).await;
        let (packet, n) =
            framing::read::<Packet>(&mut reader, shared.max_packet)
                .await
                .map_err(|e| match e.kind() {
                    io::ErrorKind::InvalidData => Error::Protocol(e.to_string()),
                    _ => e.into(),
                })?;
        shared.received.add(n);
        let msg = match packet.sum {
            Some(Sum::PacketPing(_)) => {
                shared.pong_due.notify_one();
                continue;
            }
            Some(Sum::PacketPong(_)) => {
                shared.pong_seen.notify_one();
                continue;
            }
            Some(Sum::PacketMsg(msg)) => msg,
            None => return Err(Error::Protocol("unknown packet type".into())),
        };
        let Some(i) = shared
            .channels
            .iter()
            .position(|c| i32::from(c.desc.id) == msg.channel_id)
        else {
            return Err(Error::Protocol(format!(
                "unknown channel {:#x}",
                msg.channel_id
            )));
        };
        let desc = &shared.channels[i].desc;
        let size = partial[i].len() + msg.data.len();
        if size > desc.max_message {
            return Err(Error::Protocol(format!(
                "message on channel {:#x} exceeds {} bytes",
                desc.id, desc.max_message
            )));
        }
        if !msg.eof {
            partial[i].extend_from_slice(&msg.data);
            continue;
        }
        let whole = if partial[i].is_empty() {
            msg.data
        } else {
            partial[i].extend_from_slice(&msg.data);
            std::mem::take(&mut partial[i]).freeze()
        };
        on_receive(desc.id, whole).await?;
    }
}

#[cfg(test)]
#[path = "conn_test.rs"]
mod tests;
