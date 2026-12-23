//! Trades addresses with peers and keeps enough outbound peers connected,
//! after `bft/p2p/pex/pex_reactor.go`.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::Duration;

use bytes::Bytes;
use nibiru_bft_p2p::{
    ChannelDescriptor, Error, NetAddress, NodeId, Peer, PeerEvent, Switch,
    SwitchBuilder,
};
use nibiru_bft_proto::decode;
use nibiru_bft_proto::p2p::{message::Sum, Message, PexAddrs, PexRequest};
use prost::Message as _;
use rand::seq::SliceRandom;
use rand::Rng;
use tokio::sync::mpsc;
use tokio::task::JoinSet;
use tokio::time::{interval_at, sleep, Instant};

use crate::AddrBook;

pub const PEX_CHANNEL: u8 = 0;

/// 250 addresses of 256 bytes.
const MAX_MESSAGE: usize = 64_000;
const EVENT_QUEUE: usize = 100;
const SAVE_INTERVAL: Duration = Duration::from_secs(120);
const BAN: time::Duration = time::Duration::DAY;
const MAX_ATTEMPTS: u32 = 16;
const CRAWL_AGAIN_AFTER: Duration = Duration::from_secs(120);
/// Dials in progress while crawling. The rest wait for the next round.
const MAX_CRAWL_DIALS: usize = 32;
/// Share of new addresses a seed hands out.
const SEED_NEW_PERCENT: usize = 30;

#[derive(Clone, Debug)]
pub struct PexConfig {
    /// Dialed when the book has nothing to dial.
    pub seeds: Vec<NetAddress>,
    /// Crawl the network, answer each inbound peer once, and disconnect.
    pub seed_mode: bool,
    /// How long a seed stays with a peer it dialed.
    pub seed_disconnect_after: Duration,
    /// Outbound peers to keep, not counting unconditional ones.
    pub max_outbound: usize,
    /// Average time between checks for missing peers. Peers may ask for
    /// addresses at most three times in this period.
    pub period: Duration,
}

impl Default for PexConfig {
    fn default() -> Self {
        Self {
            seeds: vec![],
            seed_mode: false,
            seed_disconnect_after: Duration::from_secs(28 * 3600),
            max_outbound: 10,
            period: Duration::from_secs(30),
        }
    }
}

/// The peer exchange. One task owns all of it, so it needs no locks.
pub struct Pex {
    book: Arc<AddrBook>,
    config: PexConfig,
    events: mpsc::Receiver<PeerEvent>,
    /// Peers that owe us an answer.
    asked: HashSet<NodeId>,
    requests: HashMap<NodeId, Requests>,
    /// Failed dials in a row, and when the last one ended.
    attempts: HashMap<NodeId, (u32, Instant)>,
    crawled: HashMap<NodeId, Instant>,
    dials: JoinSet<Dialed>,
    dialing_seeds: bool,
}

enum Dialed {
    Peer(NetAddress, Result<(), Error>),
    Seeds,
}

/// The wait before the first round. Nodes restarted together should not all ask
/// at once, but a node without peers should find some soon.
fn until_first_round(period: Duration, alone: bool) -> Duration {
    let most = if alone { period / 10 } else { period };
    rand::thread_rng().gen_range(Duration::ZERO..=most)
}

/// The wait before each later round, chosen anew each time. If two nodes that
/// know only each other dial at the same moment, each can drop the connection
/// that the other keeps, and with equal waits they would do so in every round.
/// More than a third of the period, or peers would ban us for asking too often.
fn until_round(period: Duration) -> Duration {
    period.mul_f64(rand::thread_rng().gen_range(0.75..1.25))
}

/// What a peer has asked of us.
struct Requests {
    count: u32,
    last: Instant,
}

impl Pex {
    /// Registers the channel and makes `book` the switch's address book. Run
    /// the result with [`Self::run`] once the switch has started.
    pub fn register(
        builder: &mut SwitchBuilder,
        book: Arc<AddrBook>,
        config: PexConfig,
    ) -> Result<Self, Error> {
        let channel = ChannelDescriptor {
            send_queue: 10,
            max_message: MAX_MESSAGE,
            ..ChannelDescriptor::new(PEX_CHANNEL, 1)
        };
        let events = builder.register(&[channel], EVENT_QUEUE)?;
        builder.address_book(book.clone());
        Ok(Self {
            book,
            config,
            events,
            asked: HashSet::new(),
            requests: HashMap::new(),
            attempts: HashMap::new(),
            crawled: HashMap::new(),
            dials: JoinSet::new(),
            dialing_seeds: false,
        })
    }

    /// Runs until the switch stops, then saves the book.
    pub async fn run(mut self, switch: Switch) {
        let period = self.config.period;
        let counts = switch.counts();
        let alone = counts.inbound + counts.outbound + counts.dialing == 0;
        let round = sleep(until_first_round(period, alone));
        tokio::pin!(round);
        let mut save =
            interval_at(Instant::now() + SAVE_INTERVAL, SAVE_INTERVAL);
        loop {
            tokio::select! {
                event = self.events.recv() => match event {
                    Some(event) => self.handle(&switch, event),
                    None => break,
                },
                Some(dialed) = self.dials.join_next() => match dialed {
                    Ok(Dialed::Peer(addr, result)) => self.dialed(addr, result),
                    Ok(Dialed::Seeds) | Err(_) => self.dialing_seeds = false,
                },
                () = &mut round => {
                    match self.config.seed_mode {
                        true => self.crawl(&switch),
                        false => self.find_peers(&switch, true),
                    }
                    round.as_mut().reset(Instant::now() + until_round(period));
                }
                _ = save.tick() => {
                    let book = self.book.clone();
                    tokio::task::spawn_blocking(move || save_book(&book));
                }
            }
        }
        save_book(&self.book);
    }

    fn handle(&mut self, switch: &Switch, event: PeerEvent) {
        match event {
            PeerEvent::Up(peer) if peer.is_outbound() => {
                if self.config.seed_mode || self.book.needs_more() {
                    self.ask(&peer);
                }
            }
            PeerEvent::Up(peer) => {
                // We do not ask an inbound peer yet: it chose us.
                if let Some(addr) = peer.info().net_address() {
                    self.add(addr, addr);
                }
            }
            PeerEvent::Message { peer, bytes, .. } => {
                self.receive(switch, &peer, bytes)
            }
            PeerEvent::Down { peer, .. } => {
                self.asked.remove(&peer.id());
                self.requests.remove(&peer.id());
            }
        }
    }

    fn receive(&mut self, switch: &Switch, peer: &Arc<Peer>, bytes: Bytes) {
        let id = peer.id();
        match decode::<Message>(bytes).map(|m| m.sum) {
            Ok(Some(Sum::PexRequest(_)))
                if self.config.seed_mode && !peer.is_outbound() =>
            {
                // One answer, however often the peer asks before it is gone.
                if self.record_request(id).0 == 1 {
                    send(peer, self.book.selection_with_bias(SEED_NEW_PERCENT));
                    peer.finish();
                }
            }
            Ok(Some(Sum::PexRequest(_))) => {
                let (count, since) = self.record_request(id);
                // The first two are free: a peer may ask on connecting and
                // then again in its regular round.
                if count > 2 && since < self.config.period / 3 {
                    return self.punish(peer, "asked for addresses too often");
                }
                send(peer, self.book.selection());
            }
            Ok(Some(Sum::PexAddrs(msg))) => {
                if !self.asked.remove(&id) {
                    return self.punish(peer, "sent addresses nobody asked for");
                }
                let addrs: Result<Vec<_>, _> =
                    msg.addrs.iter().map(NetAddress::from_proto).collect();
                let Ok(addrs) = addrs else {
                    return self.punish(peer, "sent an invalid address");
                };
                let source = peer.info().net_address().unwrap_or(peer.address());
                for addr in addrs {
                    self.add(addr, source);
                }
                // A seed hangs up soon, so dial what it sent right away.
                if !self.config.seed_mode
                    && self.config.seeds.iter().any(|s| s.id == id)
                {
                    self.find_peers(switch, false);
                }
            }
            Ok(None) => peer.stop_for_error("unknown peer exchange message"),
            Err(err) => peer.stop_for_error(err),
        }
    }

    /// Counts a request, and returns how many there were and the time since
    /// the one before.
    fn record_request(&mut self, id: NodeId) -> (u32, Duration) {
        let now = Instant::now();
        let r = self.requests.entry(id).or_insert(Requests {
            count: 0,
            last: now,
        });
        r.count = r.count.saturating_add(1);
        let since = now - std::mem::replace(&mut r.last, now);
        (r.count, since)
    }

    fn punish(&self, peer: &Peer, reason: &'static str) {
        self.book.ban(&peer.id(), BAN);
        peer.stop_for_error(reason);
    }

    fn add(&self, addr: NetAddress, source: NetAddress) {
        if let Err(err) = self.book.add(addr, source) {
            tracing::debug!(%addr, %err, "did not add an address to the book");
        }
    }

    fn ask(&mut self, peer: &Peer) {
        if self.asked.contains(&peer.id()) {
            return;
        }
        if peer.try_send(PEX_CHANNEL, encode(Sum::PexRequest(PexRequest {}))) {
            self.asked.insert(peer.id());
        }
    }

    /// Dials addresses from the book while outbound peers are missing. Asks a
    /// peer for more addresses if `may_ask`, and falls back to the seeds.
    fn find_peers(&mut self, switch: &Switch, may_ask: bool) {
        let counts = switch.counts();
        let missing = self
            .config
            .max_outbound
            .saturating_sub(counts.outbound + counts.dialing);
        if missing == 0 {
            return;
        }
        // The fewer peers we have, the more we rely on proven addresses.
        let new_bias = counts.outbound.min(8) as u32 * 10 + 10;
        let mut picked = HashMap::new();
        for _ in 0..missing * 3 {
            if picked.len() == missing {
                break;
            }
            if let Some(addr) = self.book.pick(new_bias) {
                if !switch.is_dialing_or_connected(&addr) {
                    picked.insert(addr.id, addr);
                }
            }
        }
        let nothing_to_dial = picked.is_empty();
        for addr in picked.into_values() {
            self.dial(switch, addr);
        }
        if !self.book.needs_more() {
            return;
        }
        self.book.reinstate();
        if may_ask {
            if let Some(peer) = switch.peers().choose(&mut rand::thread_rng()) {
                self.ask(peer);
            }
        }
        if nothing_to_dial {
            self.dial_seeds(switch);
        }
    }

    fn dial(&mut self, switch: &Switch, addr: NetAddress) {
        if let Some((failed, last)) = self.attempts.get(&addr.id) {
            if *failed > MAX_ATTEMPTS && !switch.is_persistent(&addr.id) {
                self.attempts.remove(&addr.id);
                return self.book.ban(&addr.id, BAN);
            }
            let jitter = rand::thread_rng()
                .gen_range(Duration::ZERO..Duration::from_secs(1));
            let backoff =
                Duration::from_secs(1 << (*failed).min(MAX_ATTEMPTS)) + jitter;
            if last.elapsed() < backoff {
                return;
            }
        }
        let switch = switch.clone();
        self.dials
            .spawn(async move { Dialed::Peer(addr, switch.dial(addr).await) });
    }

    fn dialed(&mut self, addr: NetAddress, result: Result<(), Error>) {
        match result {
            Ok(()) => drop(self.attempts.remove(&addr.id)),
            Err(Error::AlreadyConnected(_) | Error::Stopped) => {}
            Err(err) => {
                tracing::debug!(%addr, %err, "could not dial an address from the book");
                self.book.mark_attempt(&addr.id);
                let entry =
                    self.attempts.entry(addr.id).or_insert((0, Instant::now()));
                *entry = (entry.0 + 1, Instant::now());
            }
        }
    }

    /// Tries the seeds in random order until one is connected.
    fn dial_seeds(&mut self, switch: &Switch) {
        if self.dialing_seeds || self.config.seeds.is_empty() {
            return;
        }
        self.dialing_seeds = true;
        let mut seeds = self.config.seeds.clone();
        seeds.shuffle(&mut rand::thread_rng());
        let switch = switch.clone();
        self.dials.spawn(async move {
            for seed in seeds {
                match switch.dial(seed).await {
                    Ok(()) | Err(Error::AlreadyConnected(_)) => {
                        return Dialed::Seeds
                    }
                    Err(err) => {
                        tracing::warn!(%seed, %err, "could not dial a seed")
                    }
                }
            }
            Dialed::Seeds
        });
    }

    /// One round of a seed: leave the peers we have known long enough, then
    /// visit others for their addresses.
    fn crawl(&mut self, switch: &Switch) {
        for peer in switch.peers() {
            let connected = peer.status().send.duration;
            if connected >= self.config.seed_disconnect_after
                && !peer.is_persistent()
            {
                peer.stop();
            }
        }
        self.book.reinstate();
        if self.book.is_empty() {
            return self.dial_seeds(switch);
        }
        self.crawled
            .retain(|_, at| at.elapsed() < CRAWL_AGAIN_AFTER);
        for addr in self.book.selection() {
            if self.dials.len() >= MAX_CRAWL_DIALS {
                break;
            }
            if !self.crawled.contains_key(&addr.id)
                && !switch.is_dialing_or_connected(&addr)
            {
                self.crawled.insert(addr.id, Instant::now());
                self.dial(switch, addr);
            }
        }
    }
}

fn send(peer: &Peer, addrs: Vec<NetAddress>) {
    let addrs = addrs.iter().map(NetAddress::to_proto).collect();
    peer.try_send(PEX_CHANNEL, encode(Sum::PexAddrs(PexAddrs { addrs })));
}

fn encode(sum: Sum) -> Bytes {
    Message { sum: Some(sum) }.encode_to_vec().into()
}

fn save_book(book: &AddrBook) {
    if let Err(err) = book.save() {
        tracing::error!(%err, "could not save the address book");
    }
}

#[cfg(test)]
#[path = "reactor_test.rs"]
mod tests;
