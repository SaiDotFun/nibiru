use std::collections::{BTreeMap, HashMap, HashSet};
use std::future::Future;
use std::hash::Hash;
use std::net::{IpAddr, SocketAddr};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::Duration;

use bytes::Bytes;
use nibiru_bft_crypto::{framing, PrivateKey, SecretConnection};
use rand::Rng;
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::{mpsc, Semaphore};
use tokio::time::{sleep, timeout};
use tokio_util::sync::CancellationToken;
use tokio_util::task::TaskTracker;

use crate::conn::{Conn, Driver};
use crate::node_info::MAX_SIZE;
use crate::{
    AddressBook, ChannelDescriptor, ConnConfig, Error, NetAddress, NodeId,
    NodeInfo, Peer, PeerEvent,
};

/// Dials wait up to this much longer, so that nodes restarted together do not
/// all dial at once.
const DIAL_JITTER: Duration = Duration::from_secs(3);
const REDIAL_INTERVAL: Duration = Duration::from_secs(5);
const QUICK_REDIALS: u32 = 20;
const MAX_REDIAL_INTERVAL: Duration = Duration::from_secs(3600);

#[derive(Clone, Debug)]
pub struct SwitchConfig {
    pub conn: ConnConfig,
    pub max_inbound: usize,
    /// Peers that do not count toward `max_inbound`.
    pub unconditional: HashSet<NodeId>,
    /// Peers dialed by [`SwitchBuilder::start`] and again whenever they are lost.
    pub persistent: Vec<NetAddress>,
    pub allow_duplicate_ip: bool,
    pub dial_timeout: Duration,
    /// Limit for each of the two handshakes.
    pub handshake_timeout: Duration,
}

impl Default for SwitchConfig {
    fn default() -> Self {
        Self {
            conn: ConnConfig::default(),
            max_inbound: 40,
            unconditional: HashSet::new(),
            persistent: vec![],
            allow_duplicate_ip: false,
            dial_timeout: Duration::from_secs(1),
            handshake_timeout: Duration::from_secs(3),
        }
    }
}

/// Peers by direction, leaving out unconditional ones.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct PeerCounts {
    pub outbound: usize,
    pub inbound: usize,
    pub dialing: usize,
}

/// Connects this node to its peers. Clones share one switch.
#[derive(Clone)]
pub struct Switch(Arc<Inner>);

struct Inner {
    config: SwitchConfig,
    key: PrivateKey,
    info: NodeInfo,
    channels: Vec<ChannelDescriptor>,
    /// Channel ID to index in `queues`.
    owners: HashMap<u8, usize>,
    /// One queue per reactor. Emptied by [`Switch::stop`]; each peer's task
    /// has its own copy.
    queues: Mutex<Vec<mpsc::Sender<PeerEvent>>>,
    book: Option<Arc<dyn AddressBook>>,
    persistent: HashMap<NodeId, NetAddress>,
    peers: Mutex<BTreeMap<NodeId, Arc<Peer>>>,
    dialing: Claims<NodeId>,
    redialing: Claims<NodeId>,
    ips: Claims<IpAddr>,
    stop: CancellationToken,
    tasks: TaskTracker,
}

/// Values in use. Each may be claimed once, until its claim is dropped.
struct Claims<T: Eq + Hash>(Arc<Mutex<HashSet<T>>>);

struct Claim<T: Eq + Hash + Copy>(Arc<Mutex<HashSet<T>>>, T);

impl<T: Eq + Hash + Copy> Claims<T> {
    fn new() -> Self {
        Self(Arc::default())
    }

    fn claim(&self, value: T) -> Option<Claim<T>> {
        lock(&self.0)
            .insert(value)
            .then(|| Claim(self.0.clone(), value))
    }
}

impl<T: Eq + Hash + Copy> Drop for Claim<T> {
    fn drop(&mut self) {
        lock(&self.0).remove(&self.1);
    }
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(PoisonError::into_inner)
}

type Stream = SecretConnection<TcpStream>;

/// A switch that has not started, to which reactors add their channels.
pub struct SwitchBuilder {
    config: SwitchConfig,
    key: PrivateKey,
    info: NodeInfo,
    channels: Vec<ChannelDescriptor>,
    owners: HashMap<u8, usize>,
    queues: Vec<mpsc::Sender<PeerEvent>>,
    book: Option<Arc<dyn AddressBook>>,
}

impl SwitchBuilder {
    /// The switch fills in the channels of `info`.
    pub fn new(config: SwitchConfig, key: PrivateKey, info: NodeInfo) -> Self {
        Self {
            config,
            key,
            info,
            channels: vec![],
            owners: HashMap::new(),
            queues: vec![],
            book: None,
        }
    }

    /// Gives a reactor its channels and the queue of their events. While that
    /// queue is full, nothing more is read from a peer that sends to it.
    pub fn register(
        &mut self,
        channels: &[ChannelDescriptor],
        queue: usize,
    ) -> Result<mpsc::Receiver<PeerEvent>, Error> {
        for channel in channels {
            if self.owners.insert(channel.id, self.queues.len()).is_some() {
                return Err(Error::Setup(format!(
                    "channel {:#x} is taken",
                    channel.id
                )));
            }
            self.channels.push(channel.clone());
        }
        let (tx, rx) = mpsc::channel(queue.max(1));
        self.queues.push(tx);
        Ok(rx)
    }

    pub fn address_book(&mut self, book: Arc<dyn AddressBook>) {
        self.book = Some(book);
    }

    /// Accepts peers on `listen` and dials the persistent peers. Also returns
    /// the bound address.
    pub async fn start(
        mut self,
        listen: Option<SocketAddr>,
    ) -> Result<(Switch, Option<SocketAddr>), Error> {
        let config = self.config;
        if config.conn.pong_timeout >= config.conn.ping_interval {
            return Err(Error::Setup(
                "pong timeout must be below the ping interval".into(),
            ));
        }
        if self.info.id != NodeId::from(self.key.public()) {
            return Err(Error::Setup("node info has another key's ID".into()));
        }
        self.info.channels = self.channels.iter().map(|c| c.id).collect();
        self.info.validate()?;
        let listener = match listen {
            Some(addr) => Some(TcpListener::bind(addr).await?),
            None => None,
        };
        let bound = listener.as_ref().map(|l| l.local_addr()).transpose()?;
        let switch = Switch(Arc::new(Inner {
            persistent: config.persistent.iter().map(|a| (a.id, *a)).collect(),
            config,
            key: self.key,
            info: self.info,
            channels: self.channels,
            owners: self.owners,
            queues: Mutex::new(self.queues),
            book: self.book,
            peers: Mutex::default(),
            dialing: Claims::new(),
            redialing: Claims::new(),
            ips: Claims::new(),
            stop: CancellationToken::new(),
            tasks: TaskTracker::new(),
        }));
        if let Some(listener) = listener {
            switch.spawn(switch.clone().accept(listener));
        }
        switch.dial_all(&switch.0.config.persistent);
        Ok((switch, bound))
    }
}

impl Switch {
    /// Disconnects every peer, waits for all tasks of the switch to end, and
    /// closes the reactors' queues. Do not call it from [`Switch::spawn`].
    pub async fn stop(&self) {
        self.0.stop.cancel();
        lock(&self.0.queues).clear();
        self.0.tasks.close();
        self.0.tasks.wait().await;
    }

    /// Runs background work that is dropped when the switch stops.
    pub fn spawn(&self, work: impl Future<Output = ()> + Send + 'static) {
        let stop = self.0.stop.clone();
        self.0.tasks.spawn(async move {
            stop.run_until_cancelled(work).await;
        });
    }

    pub fn info(&self) -> &NodeInfo {
        &self.0.info
    }

    pub fn peers(&self) -> Vec<Arc<Peer>> {
        lock(&self.0.peers).values().cloned().collect()
    }

    pub fn peer(&self, id: &NodeId) -> Option<Arc<Peer>> {
        lock(&self.0.peers).get(id).cloned()
    }

    pub fn counts(&self) -> PeerCounts {
        let mut counts = PeerCounts {
            dialing: lock(&self.0.dialing.0).len(),
            ..Default::default()
        };
        for peer in self.peers() {
            if self.is_unconditional(&peer.id()) {
                continue;
            }
            match peer.is_outbound() {
                true => counts.outbound += 1,
                false => counts.inbound += 1,
            }
        }
        counts
    }

    pub fn is_unconditional(&self, id: &NodeId) -> bool {
        self.0.config.unconditional.contains(id)
    }

    pub fn is_persistent(&self, id: &NodeId) -> bool {
        self.0.persistent.contains_key(id)
    }

    /// Whether a dial to this address would be refused because we already
    /// have, or are making, a connection to it.
    pub fn is_dialing_or_connected(&self, addr: &NetAddress) -> bool {
        lock(&self.0.dialing.0).contains(&addr.id)
            || lock(&self.0.peers).contains_key(&addr.id)
            || !self.0.config.allow_duplicate_ip
                && lock(&self.0.ips.0).contains(&addr.ip)
    }

    /// Queues an encoded message to every peer that has the channel. A peer
    /// whose queue stays full for ten seconds misses it.
    pub fn broadcast(&self, channel: u8, msg: Bytes) {
        for peer in self.peers() {
            peer.send_later(channel, msg.clone());
        }
    }

    /// Tells the address book that a peer did something useful.
    pub fn mark_good(&self, id: &NodeId) {
        if let Some(book) = &self.0.book {
            book.mark_good(id);
        }
    }

    /// Dials each address in the background after a random delay.
    pub fn dial_all(&self, addrs: &[NetAddress]) {
        if let (Some(book), false) = (&self.0.book, addrs.is_empty()) {
            book.add_configured(addrs);
        }
        for addr in addrs.iter().copied() {
            let switch = self.clone();
            self.spawn(async move {
                jitter().await;
                if let Err(err) = switch.dial(addr).await {
                    tracing::info!(%addr, %err, "could not dial peer");
                }
            });
        }
    }

    /// Connects to a peer. If a persistent peer cannot be reached, the switch
    /// keeps trying after this returns.
    pub async fn dial(&self, addr: NetAddress) -> Result<(), Error> {
        let result = self.dial_once(addr).await;
        match &result {
            Ok(())
            | Err(
                Error::ConnectedToSelf
                | Error::AlreadyConnected(_)
                | Error::Stopped,
            ) => {}
            Err(_) => self.redial(addr.id),
        }
        result
    }

    async fn dial_once(&self, addr: NetAddress) -> Result<(), Error> {
        let inner = &self.0;
        let Some(_dialing) = inner.dialing.claim(addr.id) else {
            return Err(Error::AlreadyConnected(addr.id));
        };
        if self.peer(&addr.id).is_some() {
            return Err(Error::AlreadyConnected(addr.id));
        }
        let ip = self.claim_ip(addr.ip)?;
        let connect = async {
            let stream = timeout(
                inner.config.dial_timeout,
                TcpStream::connect(addr.socket_addr()),
            )
            .await
            .map_err(|_| Error::Timeout("dial"))??;
            self.upgrade(stream, Some(addr.id)).await
        };
        let (stream, info) = inner
            .stop
            .run_until_cancelled(connect)
            .await
            .unwrap_or(Err(Error::Stopped))?;
        self.add_peer(stream, info, addr, true, ip)
    }

    /// Keeps dialing a persistent peer until it is connected.
    fn redial(&self, id: NodeId) {
        let Some(addr) = self.0.persistent.get(&id).copied() else {
            return;
        };
        let Some(claim) = self.0.redialing.claim(id) else {
            return;
        };
        let switch = self.clone();
        self.spawn(async move {
            let _claim = claim;
            for attempt in 0u32.. {
                sleep(redial_delay(attempt)).await;
                jitter().await;
                if switch.peer(&id).is_some() {
                    return;
                }
                match switch.dial_once(addr).await {
                    Ok(()) | Err(Error::ConnectedToSelf) => return,
                    Err(err) => tracing::info!(%addr, attempt, %err, "could not redial peer"),
                }
            }
        });
    }

    async fn accept(self, listener: TcpListener) {
        let config = &self.0.config;
        // Counts connections still in the handshake too.
        let slots = Arc::new(Semaphore::new(
            config.max_inbound + config.unconditional.len(),
        ));
        loop {
            let Ok(slot) = slots.clone().acquire_owned().await else {
                return;
            };
            let (stream, from) = match listener.accept().await {
                Ok(accepted) => accepted,
                Err(err) => {
                    // For example, out of file descriptors.
                    tracing::error!(%err, "could not accept a connection");
                    sleep(Duration::from_millis(100)).await;
                    continue;
                }
            };
            let switch = self.clone();
            self.spawn(async move {
                match switch.accept_one(stream, from).await {
                    // The slot belongs to the connection until it ends.
                    Ok(peer) => peer.closed().await,
                    Err(err) => {
                        tracing::info!(%from, %err, "rejected an inbound peer")
                    }
                }
                drop(slot);
            });
        }
    }

    async fn accept_one(
        &self,
        stream: TcpStream,
        from: SocketAddr,
    ) -> Result<Arc<Peer>, Error> {
        let ip = self.claim_ip(from.ip().to_canonical())?;
        let (stream, info) = self.upgrade(stream, None).await?;
        let id = info.id;
        self.add_peer(stream, info, NetAddress::new(id, from), false, ip)?;
        self.peer(&id).ok_or(Error::Closed)
    }

    fn claim_ip(&self, ip: IpAddr) -> Result<Option<Claim<IpAddr>>, Error> {
        if self.0.config.allow_duplicate_ip {
            return Ok(None);
        }
        self.0.ips.claim(ip).map(Some).ok_or(Error::DuplicateIp(ip))
    }

    /// Encrypts the stream, swaps node infos, and checks who the peer is.
    async fn upgrade(
        &self,
        stream: TcpStream,
        dialed: Option<NodeId>,
    ) -> Result<(Stream, NodeInfo), Error> {
        let Inner {
            config, key, info, ..
        } = &*self.0;
        stream.set_nodelay(true)?;
        let mut stream = timeout(
            config.handshake_timeout,
            SecretConnection::handshake(stream, key),
        )
        .await
        .map_err(|_| Error::Timeout("encrypted handshake"))??;
        let id = NodeId::from(stream.remote_public_key());
        if let Some(expected) = dialed.filter(|d| *d != id) {
            return Err(Error::WrongId {
                expected,
                got: id.to_string(),
            });
        }
        if id == info.id {
            return Err(Error::ConnectedToSelf);
        }
        let swap = async {
            framing::write(&mut stream, &info.to_proto()).await?;
            framing::read(&mut stream, MAX_SIZE).await
        };
        let (theirs, _) = timeout(config.handshake_timeout, swap)
            .await
            .map_err(|_| Error::Timeout("node info"))??;
        let theirs = NodeInfo::from_proto(theirs, id)?;
        info.compatible_with(&theirs)?;
        Ok((stream, theirs))
    }

    fn add_peer(
        &self,
        stream: Stream,
        info: NodeInfo,
        address: NetAddress,
        outbound: bool,
        ip: Option<Claim<IpAddr>>,
    ) -> Result<(), Error> {
        let inner = &self.0;
        let id = info.id;
        let (conn, driver) =
            Conn::new(&inner.channels, inner.config.conn.clone());
        let peer = Arc::new(Peer::new(
            info,
            address,
            outbound,
            self.is_persistent(&id),
            self.is_unconditional(&id),
            conn,
        ));
        {
            let mut peers = lock(&inner.peers);
            if inner.stop.is_cancelled() {
                return Err(Error::Stopped);
            }
            if peers.contains_key(&id) {
                return Err(Error::AlreadyConnected(id));
            }
            let counted =
                |p: &Arc<Peer>| !p.is_outbound() && !p.is_unconditional();
            if counted(&peer)
                && peers.values().filter(|p| counted(p)).count()
                    >= inner.config.max_inbound
            {
                return Err(Error::TooManyPeers);
            }
            peers.insert(id, peer.clone());
        }
        tracing::info!(%address, outbound, "added peer");
        inner
            .tasks
            .spawn(self.clone().run_peer(peer, stream, driver, ip));
        Ok(())
    }

    /// Owns the peer until its connection has ended and every reactor has been
    /// told.
    async fn run_peer(
        self,
        peer: Arc<Peer>,
        stream: Stream,
        driver: Driver,
        ip: Option<Claim<IpAddr>>,
    ) {
        let inner = &self.0;
        let queues = Arc::new(lock(&inner.queues).clone());
        let up = async {
            for queue in queues.iter() {
                // An error means the reactor has ended.
                let _ = queue.send(PeerEvent::Up(peer.clone())).await;
            }
        };
        if inner.stop.run_until_cancelled(up).await.is_none() {
            peer.stop();
        }
        let (reader, writer) = tokio::io::split(stream);
        let (switch, source, targets) =
            (self.clone(), peer.clone(), queues.clone());
        let run = driver.run(reader, writer, move |channel, bytes| {
            let queue = switch
                .0
                .owners
                .get(&channel)
                .and_then(|i| targets.get(*i))
                .cloned();
            let event = PeerEvent::Message {
                peer: source.clone(),
                channel,
                bytes,
            };
            async move {
                if let Some(queue) = queue {
                    let _ = queue.send(event).await;
                }
                Ok(())
            }
        });
        tokio::pin!(run);
        let result = tokio::select! {
            result = &mut run => result,
            _ = inner.stop.cancelled() => {
                peer.stop();
                run.await
            }
        };
        let reason = peer
            .take_fault()
            .or(result.err())
            .map(|err| err.to_string());
        tracing::info!(peer = %peer.address(), reason, "peer is gone");
        let down = async {
            for queue in queues.iter() {
                let event = PeerEvent::Down {
                    peer: peer.clone(),
                    reason: reason.clone(),
                };
                let _ = queue.send(event).await;
            }
        };
        inner.stop.run_until_cancelled(down).await;
        lock(&inner.peers).remove(&peer.id());
        drop(ip);
        if reason.is_some() {
            self.redial(peer.id());
        }
    }
}

/// Five seconds twenty times, then growing threefold up to an hour. Go gives
/// up after a day; a peer named in the settings should not be forgotten.
fn redial_delay(attempt: u32) -> Duration {
    match attempt.checked_sub(QUICK_REDIALS) {
        None if attempt == 0 => Duration::ZERO,
        None => REDIAL_INTERVAL,
        Some(n) => Duration::from_secs(3u64.saturating_pow(n + 1))
            .min(MAX_REDIAL_INTERVAL),
    }
}

async fn jitter() {
    let wait = rand::thread_rng().gen_range(Duration::ZERO..DIAL_JITTER);
    sleep(wait).await;
}

#[cfg(test)]
#[path = "switch_test.rs"]
mod tests;
