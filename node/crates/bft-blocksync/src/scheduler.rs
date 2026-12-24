use std::collections::{BTreeMap, VecDeque};
use std::fmt;
use std::time::Duration;

use crate::pace::Pace;

/// Requests that one peer may owe us.
pub const MAX_PER_PEER: usize = 20;
/// Heights asked for or held ahead of the next block to apply.
pub const MAX_WINDOW: usize = 512;
/// Above this many bytes of held blocks, the window stops growing.
pub const MAX_BUFFERED: usize = 256 << 20;
/// The nearest heights are asked of two peers, so that one slow peer costs no
/// time.
pub const ASKED_TWICE: usize = 50;
/// A peer that owes us blocks and sends nothing for this long is dropped.
pub const PEER_TIMEOUT: Duration = Duration::from_secs(15);
/// A request without an answer is made again after this long.
pub const REQUEST_TIMEOUT: Duration = Duration::from_secs(30);
/// How long a peer that broke a rule is ignored.
pub const BAN: Duration = Duration::from_secs(60);
/// Time to find peers before their absence means anything.
const CONNECT_WAIT: Duration = Duration::from_secs(3);

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Action<P> {
    Request {
        peer: P,
        height: i64,
    },
    /// The scheduler has already forgotten the peer.
    Disconnect {
        peer: P,
        reason: Reason,
    },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Reason {
    Silent,
    Unrequested,
    BadBlock,
}

impl fmt::Display for Reason {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Silent => "sent none of the blocks we asked for",
            Self::Unrequested => "sent a block we did not ask for",
            Self::BadBlock => "sent a block that failed its checks",
        })
    }
}

/// Chooses the peer for each block and holds blocks until they are applied.
///
/// `P` names a peer. `B` is a decoded block with its extended commit. `now` is
/// a monotonic clock. After a disconnect, pass nothing from the old connection.
pub struct Scheduler<P, B> {
    started: Duration,
    start: i64,
    /// The next height to apply, and the height of `window[0]`.
    height: i64,
    window: VecDeque<Slot<P, B>>,
    buffered: usize,
    peers: BTreeMap<P, Peer>,
    /// When each ban ends.
    banned: BTreeMap<P, Duration>,
    no_block_timeout: Duration,
    pace: Pace,
}

struct Slot<P, B> {
    /// `None` until the block arrives.
    held: Option<Held<P, B>>,
    /// Requests that expired or whose peer went, and blocks that were bad. Each
    /// one adds a peer to ask. Otherwise peers that come back after every
    /// timeout, and are tried first again, could keep a height for good.
    failed: usize,
}

struct Held<P, B> {
    from: P,
    size: usize,
    block: B,
}

struct Peer {
    base: i64,
    height: i64,
    /// By height, also for blocks that another peer sent first.
    requests: BTreeMap<i64, Request>,
    /// Smoothed. Zero until the first answer, so new peers are tried first.
    reply_time: Duration,
    /// The last answer, or the first request after a pause.
    heard: Duration,
}

struct Request {
    sent: Duration,
    /// The peer said it lacks the block.
    refused: bool,
}

impl Peer {
    /// Heights that it still has to answer.
    fn waiting(&self) -> impl Iterator<Item = i64> + '_ {
        self.requests
            .iter()
            .filter(|(_, r)| !r.refused)
            .map(|(h, _)| *h)
    }

    fn owes(&self) -> usize {
        self.waiting().count()
    }

    fn can_send(&self, height: i64) -> bool {
        (self.base..=self.height).contains(&height)
            && !self.requests.contains_key(&height)
    }
}

impl<P: Ord + Clone, B> Scheduler<P, B> {
    /// `height` is the first block to fetch. Without a new block for
    /// `no_block_timeout`, syncing ends whatever height peers claim.
    pub fn new(now: Duration, height: i64, no_block_timeout: Duration) -> Self {
        Self {
            started: now,
            start: height,
            height,
            window: VecDeque::new(),
            buffered: 0,
            peers: BTreeMap::new(),
            banned: BTreeMap::new(),
            no_block_timeout,
            pace: Pace::new(no_block_timeout),
        }
    }

    /// The next height to apply.
    pub fn height(&self) -> i64 {
        self.height
    }

    /// A peer reported the blocks it has.
    pub fn status(
        &mut self,
        now: Duration,
        peer: P,
        base: i64,
        height: i64,
    ) -> Vec<Action<P>> {
        let known = self.peers.get_mut(&peer);
        let shrank = known
            .as_ref()
            .is_some_and(|p| base < p.base || height < p.height);
        if base < 0 || base > height || shrank {
            self.ban(now, &peer);
        } else if let Some(known) = known {
            (known.base, known.height) = (base, height);
        } else if self.banned.get(&peer).is_none_or(|&until| now >= until) {
            let requests = BTreeMap::new();
            let new = Peer {
                base,
                height,
                requests,
                reply_time: Duration::ZERO,
                heard: now,
            };
            self.peers.insert(peer, new);
        }
        self.request(now)
    }

    /// The connection ended. Blocks it sent stay: they are checked anyway.
    pub fn peer_removed(&mut self, now: Duration, peer: &P) -> Vec<Action<P>> {
        self.forget(peer);
        self.request(now)
    }

    /// Whether the peer owes us this block. Lets the caller refuse a message
    /// before it decodes all of it.
    pub fn expects(&self, peer: &P, height: i64) -> bool {
        let request = self.peers.get(peer).and_then(|p| p.requests.get(&height));
        request.is_some_and(|r| !r.refused)
    }

    /// A peer sent a block that it does not owe us. Such an answer may come
    /// after its request expired, once the block was applied.
    pub fn unexpected(
        &mut self,
        now: Duration,
        peer: &P,
        height: i64,
    ) -> Vec<Action<P>> {
        let late = (self.start..self.height).contains(&height);
        if late || !self.forget(peer) {
            return Vec::new();
        }
        let mut actions = vec![Action::Disconnect {
            peer: peer.clone(),
            reason: Reason::Unrequested,
        }];
        actions.extend(self.request(now));
        actions
    }

    /// A peer sent a block of `size` bytes.
    pub fn block(
        &mut self,
        now: Duration,
        peer: &P,
        height: i64,
        size: usize,
        block: B,
    ) -> Vec<Action<P>> {
        if !self.expects(peer, height) {
            return self.unexpected(now, peer, height);
        }
        let Some(sender) = self.peers.get_mut(peer) else {
            return Vec::new();
        };
        let Some(Request { sent, .. }) = sender.requests.remove(&height) else {
            return Vec::new();
        };
        sender.heard = now;
        let took = now.saturating_sub(sent);
        sender.reply_time = if sender.reply_time.is_zero() {
            took
        } else {
            (sender.reply_time * 3 + took) / 4
        };
        let slot = usize::try_from(height - self.height).ok();
        let slot = slot.and_then(|n| self.window.get_mut(n));
        if let Some(Slot {
            held: held @ None, ..
        }) = slot
        {
            *held = Some(Held {
                from: peer.clone(),
                size,
                block,
            });
            self.buffered += size;
        }
        self.request(now)
    }

    /// A peer said that it does not have a block.
    pub fn no_block(
        &mut self,
        now: Duration,
        peer: &P,
        height: i64,
    ) -> Vec<Action<P>> {
        if let Some(peer) = self.peers.get_mut(peer) {
            if let Some(request) = peer.requests.get_mut(&height) {
                request.refused = true;
                peer.heard = now;
            }
        }
        self.request(now)
    }

    /// Call this at least every 100 ms.
    pub fn tick(&mut self, now: Duration) -> Vec<Action<P>> {
        self.banned.retain(|_, until| now < *until);
        let mut actions = Vec::new();
        let mut failed = Vec::new();
        self.peers.retain(|id, peer| {
            if peer.owes() > 0 && now.saturating_sub(peer.heard) >= PEER_TIMEOUT
            {
                actions.push(Action::Disconnect {
                    peer: id.clone(),
                    reason: Reason::Silent,
                });
                failed.extend(peer.waiting());
                return false;
            }
            let reply_time = &mut peer.reply_time;
            peer.requests.retain(|height, request| {
                let expired =
                    now.saturating_sub(request.sent) >= REQUEST_TIMEOUT;
                if expired && !request.refused {
                    *reply_time = REQUEST_TIMEOUT; // Now the last choice.
                    failed.push(*height);
                }
                !expired
            });
            true
        });
        self.count_failed(failed);
        actions.extend(self.request(now));
        actions
    }

    /// The block `ahead` of the next one to apply, and its successor, whose last
    /// commit proves it. Each with its sender. `None` until both are here.
    pub fn pair(&self, ahead: usize) -> Option<[(&P, &B); 2]> {
        let held = |n| self.window.get(n)?.held.as_ref();
        match (held(ahead), held(ahead + 1)) {
            (Some(first), Some(second)) => Some([
                (&first.from, &first.block),
                (&second.from, &second.block),
            ]),
            _ => None,
        }
    }

    /// The first of [`Self::pair`] 0 was applied. Takes its header time and
    /// the wall clock in Unix nanoseconds.
    pub fn applied(&mut self, now: Duration, block_time: i128, wall: i128) {
        // Empty if its sender was banned in the meantime.
        if let Some(held) = self.window.pop_front().and_then(|slot| slot.held) {
            self.buffered -= held.size;
        }
        self.height += 1;
        self.pace.applied(now, block_time, wall);
    }

    /// A block of `peer` failed its checks. All its blocks are fetched again.
    pub fn rejected(&mut self, now: Duration, peer: P) -> Vec<Action<P>> {
        let mut actions = Vec::new();
        if self.ban(now, &peer) {
            actions.push(Action::Disconnect {
                peer,
                reason: Reason::BadBlock,
            });
        }
        actions.extend(self.request(now));
        actions
    }

    /// Whether peers have no block that we could still apply.
    pub fn at_tip(&self) -> bool {
        self.height >= self.ceiling()
    }

    /// Whether the next block is the last one that peers have. The last block
    /// has no successor to prove it.
    pub fn synced(&self) -> bool {
        // A ceiling of zero is a new network, or only peers that lack our next block.
        let ceiling = self.ceiling();
        let new_network = || self.peers.values().any(|p| p.base <= self.height);
        self.height >= ceiling && (ceiling > 0 || new_network())
    }

    /// Whether to hand over to consensus, which fetches the last block.
    pub fn caught_up(&self, now: Duration) -> bool {
        if self.peers.is_empty() {
            return false;
        }
        if self.synced() {
            return true;
        }
        // Peers can claim any height. Do not wait for blocks that never come.
        let elapsed = now.saturating_sub(self.started);
        if self.height > self.start {
            elapsed >= CONNECT_WAIT && self.pace.caught_up(now)
        } else {
            elapsed >= CONNECT_WAIT + self.no_block_timeout
        }
    }

    /// The last height that peers can bring us to without a gap, or 0.
    fn ceiling(&self) -> i64 {
        let mut ranges: Vec<_> =
            self.peers.values().map(|p| (p.base, p.height)).collect();
        ranges.sort_unstable();
        let mut ceiling = 0;
        for (base, height) in ranges {
            let joined = ceiling >= self.height && base - 1 <= ceiling;
            if base <= self.height || joined {
                ceiling = ceiling.max(height);
            }
        }
        ceiling
    }

    /// Forgets a peer and its blocks. Returns whether it was connected.
    fn ban(&mut self, now: Duration, peer: &P) -> bool {
        self.banned.insert(peer.clone(), now + BAN);
        for slot in &mut self.window {
            if let Some(held) = slot.held.take_if(|held| held.from == *peer) {
                self.buffered -= held.size;
                slot.failed += 1;
            }
        }
        self.forget(peer)
    }

    /// Returns whether it was connected.
    fn forget(&mut self, peer: &P) -> bool {
        let Some(peer) = self.peers.remove(peer) else {
            return false;
        };
        self.count_failed(peer.waiting());
        true
    }

    fn count_failed(&mut self, heights: impl IntoIterator<Item = i64>) {
        for height in heights {
            let slot = usize::try_from(height - self.height).ok();
            if let Some(slot) = slot.and_then(|n| self.window.get_mut(n)) {
                slot.failed += 1;
            }
        }
    }

    /// Opens the window and asks for every block that nobody owes us.
    fn request(&mut self, now: Duration) -> Vec<Action<P>> {
        let ceiling = self.ceiling();
        let room = MAX_WINDOW.min(self.peers.len() * MAX_PER_PEER);
        while self.window.len() < room
            && self.window.len() as i64 <= ceiling - self.height
            && (self.window.len() < 2 || self.buffered < MAX_BUFFERED)
        {
            self.window.push_back(Slot {
                held: None,
                failed: 0,
            });
        }

        // Counted once, since the loop below looks at every peer for every height.
        let mut owes: Vec<_> = self.peers.values().map(Peer::owes).collect();
        let mut asked = vec![0; self.window.len()];
        for peer in self.peers.values() {
            for (height, _) in peer.requests.iter().filter(|(_, r)| !r.refused) {
                let slot = usize::try_from(height - self.height).ok();
                if let Some(asked) = slot.and_then(|n| asked.get_mut(n)) {
                    *asked += 1;
                }
            }
        }

        let mut actions = Vec::new();
        for (n, asked) in asked.into_iter().enumerate() {
            let Slot { held, failed } = &self.window[n];
            if held.is_some() {
                continue;
            }
            let copies = failed + if n < ASKED_TWICE { 2 } else { 1 };
            let height = self.height + n as i64;
            for _ in asked..copies {
                let peers = self.peers.iter_mut().zip(&mut owes);
                let able = peers.filter(|((_, p), owes)| {
                    **owes < MAX_PER_PEER && p.can_send(height)
                });
                // The peer whose answer should arrive first.
                let best = able.min_by_key(|((_, p), owes)| {
                    p.reply_time * (**owes as u32 + 1)
                });
                let Some(((id, peer), owes)) = best else {
                    if owes.iter().all(|owes| *owes >= MAX_PER_PEER) {
                        return actions;
                    }
                    break;
                };
                if *owes == 0 {
                    peer.heard = now;
                }
                *owes += 1;
                peer.requests.insert(
                    height,
                    Request {
                        sent: now,
                        refused: false,
                    },
                );
                actions.push(Action::Request {
                    peer: id.clone(),
                    height,
                });
            }
        }
        actions
    }

    #[cfg(test)]
    pub(crate) fn check_bounds(&self) {
        assert!(self.window.len() <= MAX_WINDOW);
        assert!(self.peers.values().all(|p| p.owes() <= MAX_PER_PEER));
        let held: usize = self
            .window
            .iter()
            .flat_map(|s| &s.held)
            .map(|h| h.size)
            .sum();
        assert_eq!(held, self.buffered);
    }
}
