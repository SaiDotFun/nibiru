use std::sync::atomic::{AtomicI64, Ordering::Relaxed};
use std::sync::{Arc, Mutex, PoisonError};

use bytes::Bytes;
use tokio::sync::Semaphore;

use crate::conn::{Conn, ConnStatus};
use crate::{BoxError, Error, NetAddress, NodeId, NodeInfo};

/// Broadcasts that may wait for room in one peer's queues.
const MAX_WAITING: usize = 64;

/// A connected node that has passed every check.
pub struct Peer {
    info: NodeInfo,
    address: NetAddress,
    outbound: bool,
    persistent: bool,
    unconditional: bool,
    conn: Conn,
    height: AtomicI64,
    waiting: Arc<Semaphore>,
    fault: Mutex<Option<Error>>,
}

impl Peer {
    pub(crate) fn new(
        info: NodeInfo,
        address: NetAddress,
        outbound: bool,
        persistent: bool,
        unconditional: bool,
        conn: Conn,
    ) -> Self {
        Self {
            info,
            address,
            outbound,
            persistent,
            unconditional,
            conn,
            height: AtomicI64::new(0),
            waiting: Arc::new(Semaphore::new(MAX_WAITING)),
            fault: Mutex::new(None),
        }
    }

    pub fn id(&self) -> NodeId {
        self.info.id
    }

    pub fn info(&self) -> &NodeInfo {
        &self.info
    }

    /// The address we dialed, or the one the peer connected from. For an
    /// inbound peer the port is not one it listens on.
    pub fn address(&self) -> NetAddress {
        self.address
    }

    pub fn is_outbound(&self) -> bool {
        self.outbound
    }

    pub fn is_persistent(&self) -> bool {
        self.persistent
    }

    /// Whether limits on the number of peers leave this one out.
    pub fn is_unconditional(&self) -> bool {
        self.unconditional
    }

    /// The height the peer last reported to consensus, or 0. The mempool and
    /// evidence reactors use it to hold back what the peer cannot check yet.
    pub fn height(&self) -> i64 {
        self.height.load(Relaxed)
    }

    pub fn set_height(&self, height: i64) {
        self.height.store(height, Relaxed);
    }

    /// Queues an encoded message, waiting up to ten seconds for room. Returns
    /// false if it was not queued, also when the peer lacks the channel.
    pub async fn send(&self, channel: u8, msg: Bytes) -> bool {
        self.info.channels.contains(&channel)
            && self.conn.send(channel, msg).await
    }

    /// Queues an encoded message if there is room now.
    pub fn try_send(&self, channel: u8, msg: Bytes) -> bool {
        self.info.channels.contains(&channel) && self.conn.try_send(channel, msg)
    }

    /// Whether everything queued on the channel has been sent. Only a hint.
    pub fn can_send(&self, channel: u8) -> bool {
        self.conn.can_send(channel)
    }

    pub(crate) fn send_later(self: &Arc<Self>, channel: u8, msg: Bytes) {
        if !self.info.channels.contains(&channel)
            || self.try_send(channel, msg.clone())
        {
            return;
        }
        let Ok(permit) = self.waiting.clone().try_acquire_owned() else {
            tracing::debug!(peer = %self.id(), channel, "dropped a broadcast to a slow peer");
            return;
        };
        let peer = self.clone();
        tokio::spawn(async move {
            peer.send(channel, msg).await;
            drop(permit);
        });
    }

    /// Disconnects without blame. A persistent peer is not dialed again.
    pub fn stop(&self) {
        self.conn.close();
    }

    /// Sends what is queued, then disconnects without blame.
    pub fn finish(&self) {
        self.conn.drain();
    }

    /// Disconnects because of something the peer did. A persistent peer is
    /// dialed again.
    pub fn stop_for_error(&self, reason: impl Into<BoxError>) {
        self.fault
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .get_or_insert(Error::Reactor(reason.into()));
        self.conn.close();
    }

    pub(crate) fn take_fault(&self) -> Option<Error> {
        self.fault
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .take()
    }

    /// Resolves once the connection has ended.
    pub async fn closed(&self) {
        self.conn.closed().await;
    }

    pub fn is_running(&self) -> bool {
        !self.conn.is_closed()
    }

    pub fn status(&self) -> ConnStatus {
        self.conn.status()
    }
}
