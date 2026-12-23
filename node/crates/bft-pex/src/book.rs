//! Known addresses, after `bft/p2p/pex/addrbook.go`.
//!
//! An address starts in up to four of 256 "new" buckets and moves to one of 64
//! "old" buckets once the peer proves useful. The bucket depends on the
//! network the address, and whoever told us of it, belong to. One network can
//! therefore only fill a few buckets, however many addresses it sends.

use std::collections::{HashMap, HashSet};
use std::hash::{BuildHasher, RandomState};
use std::io::{self, Write};
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};
use std::path::PathBuf;
use std::sync::{Mutex, MutexGuard, PoisonError};

use nibiru_bft_p2p::{AddressBook, NetAddress, NodeId};
use rand::seq::{IteratorRandom, SliceRandom};
use rand::Rng;
use serde::{Deserialize, Serialize};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};

const NEW: u8 = 1;
const OLD: u8 = 2;
const NEW_BUCKETS: usize = 256;
const OLD_BUCKETS: usize = 64;
/// Go checks `len > 64` before it adds, so a bucket holds one more.
const BUCKET_SIZE: usize = 65;
const NEW_BUCKETS_PER_GROUP: u64 = 32;
const OLD_BUCKETS_PER_GROUP: u64 = 4;
const MAX_NEW_BUCKETS_PER_ADDRESS: usize = 4;
const ENOUGH: usize = 1000;
const MIN_SELECTION: usize = 32;
const MAX_SELECTION: usize = 250;

#[derive(Debug, PartialEq, Eq, thiserror::Error)]
pub enum AddError {
    #[error("the IP cannot be dialed")]
    Invalid,
    #[error("the address is our own")]
    Ourselves,
    #[error("the peer is banned")]
    Banned,
    #[error("the peer, or the one that sent its address, is private")]
    Private,
    #[error("the address is not on the public internet")]
    Unroutable,
}

pub struct AddrBook {
    path: PathBuf,
    /// Accept only public addresses.
    strict: bool,
    our_id: NodeId,
    /// Peers whose addresses must not reach others.
    private: HashSet<NodeId>,
    /// Places addresses in buckets. New in each process, as in Go, so nobody
    /// can work out which addresses share a bucket.
    hasher: RandomState,
    state: Mutex<State>,
}

#[derive(Default)]
struct State {
    /// Go writes this to the file but places nothing by it alone.
    key: String,
    known: HashMap<NodeId, Known>,
    banned: HashMap<NodeId, Known>,
    new: Vec<Vec<NodeId>>,
    old: Vec<Vec<NodeId>>,
}

/// One address as the file stores it.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
struct Known {
    addr: NetAddress,
    src: NetAddress,
    buckets: Vec<usize>,
    attempts: i32,
    bucket_type: u8,
    #[serde(with = "time::serde::rfc3339")]
    last_attempt: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    last_success: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    last_ban_time: OffsetDateTime,
}

#[derive(Serialize, Deserialize)]
struct File {
    key: String,
    addrs: Vec<Known>,
}

/// Go's zero `time.Time`: midnight on January 1 of year 1.
fn never() -> OffsetDateTime {
    let first = time::Date::from_ordinal_date(1, 1).unwrap_or(time::Date::MIN);
    PrimitiveDateTime::new(first, time::Time::MIDNIGHT).assume_utc()
}

impl Known {
    /// Whether a new address is not worth its place.
    fn is_bad(&self, now: OffsetDateTime) -> bool {
        let idle = now - self.last_attempt;
        if self.bucket_type == OLD || idle < Duration::MINUTE {
            return false;
        }
        let never_worked = self.last_success == never() && self.attempts >= 3;
        let stopped_working =
            now - self.last_success > Duration::WEEK && self.attempts >= 10;
        idle > Duration::WEEK || never_worked || stopped_working
    }
}

impl State {
    fn bucket(&mut self, kind: u8, i: usize) -> &mut Vec<NodeId> {
        match kind {
            OLD => &mut self.old[i],
            _ => &mut self.new[i],
        }
    }

    fn count(&self, kind: u8) -> usize {
        self.known
            .values()
            .filter(|k| k.bucket_type == kind)
            .count()
    }

    /// Puts an address in a bucket that has room.
    fn insert(&mut self, mut known: Known, i: usize) {
        let id = known.addr.id;
        if !known.buckets.contains(&i) {
            known.buckets.push(i);
            self.bucket(known.bucket_type, i).push(id);
        }
        self.known.insert(id, known);
    }

    fn remove(&mut self, id: &NodeId) -> Option<Known> {
        let mut known = self.known.remove(id)?;
        for i in std::mem::take(&mut known.buckets) {
            self.bucket(known.bucket_type, i)
                .retain(|other| other != id);
        }
        Some(known)
    }

    fn insert_new(&mut self, mut known: Known, i: usize, now: OffsetDateTime) {
        known.bucket_type = NEW;
        if !known.buckets.contains(&i) && self.new[i].len() >= BUCKET_SIZE {
            self.expire_new(i, now);
        }
        self.insert(known, i);
    }

    /// Takes a bad address out of a full bucket, or else the one tried longest
    /// ago.
    fn expire_new(&mut self, i: usize, now: OffsetDateTime) {
        let known = || self.new[i].iter().filter_map(|id| self.known.get(id));
        let victim = known()
            .find(|k| k.is_bad(now))
            .or_else(|| known().min_by_key(|k| k.last_attempt))
            .map(|k| k.addr.id);
        let Some(victim) = victim else { return };
        self.new[i].retain(|id| *id != victim);
        if let Some(known) = self.known.get_mut(&victim) {
            known.buckets.retain(|b| *b != i);
            if known.buckets.is_empty() {
                self.known.remove(&victim);
            }
        }
    }

    fn pick(&self, kind: u8, count: usize) -> Vec<NetAddress> {
        let of_kind = self
            .known
            .values()
            .filter(|k| k.bucket_type == kind)
            .map(|k| k.addr);
        of_kind.choose_multiple(&mut rand::thread_rng(), count)
    }
}

impl AddrBook {
    /// Reads the book at `path`, or starts an empty one if there is no file.
    pub fn open(
        path: PathBuf,
        strict: bool,
        our_id: NodeId,
        private: HashSet<NodeId>,
    ) -> io::Result<Self> {
        let mut state = State {
            key: format!("{:024x}", rand::thread_rng().gen::<u128>() >> 32),
            new: vec![vec![]; NEW_BUCKETS],
            old: vec![vec![]; OLD_BUCKETS],
            ..Default::default()
        };
        match std::fs::read(&path) {
            Ok(bytes) => {
                let file: File = serde_json::from_slice(&bytes)?;
                state.key = file.key;
                for known in file.addrs {
                    let limit = if known.bucket_type == OLD {
                        OLD_BUCKETS
                    } else {
                        NEW_BUCKETS
                    };
                    let fits = known.buckets.iter().all(|i| *i < limit);
                    if !fits || !matches!(known.bucket_type, NEW | OLD) {
                        let msg = format!(
                            "{}: bad bucket for {}",
                            path.display(),
                            known.addr
                        );
                        return Err(io::Error::new(
                            io::ErrorKind::InvalidData,
                            msg,
                        ));
                    }
                    // Replaces an earlier entry of the same ID.
                    state.remove(&known.addr.id);
                    for i in &known.buckets {
                        state.bucket(known.bucket_type, *i).push(known.addr.id);
                    }
                    if !known.buckets.is_empty() {
                        state.known.insert(known.addr.id, known);
                    }
                }
            }
            Err(err) if err.kind() == io::ErrorKind::NotFound => {}
            Err(err) => return Err(err),
        }
        let hasher = RandomState::new();
        Ok(Self {
            path,
            strict,
            our_id,
            private,
            hasher,
            state: Mutex::new(state),
        })
    }

    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Writes the book, replacing the old file only once the new one is
    /// complete.
    pub fn save(&self) -> io::Result<()> {
        let file = {
            let state = self.state();
            File {
                key: state.key.clone(),
                addrs: state.known.values().cloned().collect(),
            }
        };
        let mut json = vec![];
        let tabs = serde_json::ser::PrettyFormatter::with_indent(b"\t");
        file.serialize(&mut serde_json::Serializer::with_formatter(
            &mut json, tabs,
        ))?;
        let temp = self.path.with_extension("tmp");
        let mut out = std::fs::File::create(&temp)?;
        out.write_all(&json)?;
        out.sync_all()?;
        std::fs::rename(temp, &self.path)
    }

    /// Adds an address heard from `source`. One that is already known goes
    /// into further buckets, each less likely than the one before.
    pub fn add(
        &self,
        addr: NetAddress,
        source: NetAddress,
    ) -> Result<(), AddError> {
        let mut state = self.state();
        if !addr.valid() {
            return Err(AddError::Invalid);
        }
        if addr.id == self.our_id {
            return Err(AddError::Ourselves);
        }
        if state.banned.contains_key(&addr.id) {
            return Err(AddError::Banned);
        }
        if self.private.contains(&addr.id) || self.private.contains(&source.id) {
            return Err(AddError::Private);
        }
        if self.strict && !addr.routable() {
            return Err(AddError::Unroutable);
        }
        let now = OffsetDateTime::now_utc();
        let known = match state.known.get(&addr.id) {
            // Nobody can move a node that has proven useful to another IP.
            Some(k) if k.bucket_type == OLD => return Ok(()),
            Some(k) if k.buckets.len() >= MAX_NEW_BUCKETS_PER_ADDRESS => {
                return Ok(())
            }
            Some(k) => {
                if rand::thread_rng().gen_range(0..2 * k.buckets.len().max(1))
                    != 0
                {
                    return Ok(());
                }
                k.clone()
            }
            None => Known {
                addr,
                src: source,
                buckets: vec![],
                attempts: 0,
                bucket_type: NEW,
                last_attempt: now,
                last_success: never(),
                last_ban_time: never(),
            },
        };
        state.insert_new(known, self.new_bucket(&addr, &source), now);
        Ok(())
    }

    pub fn remove(&self, id: &NodeId) {
        self.state().remove(id);
    }

    pub fn contains(&self, id: &NodeId) -> bool {
        self.state().known.contains_key(id)
    }

    /// Whether the peer proved useful and has not been banned since.
    pub fn is_good(&self, id: &NodeId) -> bool {
        self.state()
            .known
            .get(id)
            .is_some_and(|k| k.bucket_type == OLD)
    }

    pub fn is_banned(&self, id: &NodeId) -> bool {
        self.state().banned.contains_key(id)
    }

    pub fn len(&self) -> usize {
        self.state().known.len()
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    pub fn needs_more(&self) -> bool {
        self.len() < ENOUGH
    }

    pub fn mark_attempt(&self, id: &NodeId) {
        if let Some(known) = self.state().known.get_mut(id) {
            known.attempts = known.attempts.saturating_add(1);
            known.last_attempt = OffsetDateTime::now_utc();
        }
    }

    /// Records that the peer was useful and moves it to an old bucket. If that
    /// is full, the old address tried longest ago becomes a new one again.
    pub fn mark_good(&self, id: &NodeId) {
        let now = OffsetDateTime::now_utc();
        let mut state = self.state();
        let Some(known) = state.known.get_mut(id) else {
            return;
        };
        known.attempts = 0;
        known.last_attempt = now;
        known.last_success = now;
        if known.bucket_type == OLD {
            return;
        }
        let Some(mut known) = state.remove(id) else {
            return;
        };
        let i = self.old_bucket(&known.addr);
        if state.old[i].len() >= BUCKET_SIZE {
            let oldest = state.old[i]
                .iter()
                .filter_map(|id| state.known.get(id))
                .min_by_key(|k| k.last_attempt)
                .map(|k| k.addr.id);
            if let Some(oldest) = oldest.and_then(|id| state.remove(&id)) {
                let j = self.new_bucket(&oldest.addr, &oldest.src);
                state.insert_new(oldest, j, now);
            }
        }
        known.bucket_type = OLD;
        state.insert(known, i);
    }

    /// Takes a peer out of the book and refuses it for a while.
    pub fn ban(&self, id: &NodeId, period: Duration) {
        let mut state = self.state();
        if let Some(mut known) = state.remove(id) {
            known.last_ban_time = OffsetDateTime::now_utc() + period;
            state.banned.insert(*id, known);
        }
    }

    /// Takes back peers whose ban is over, as new addresses.
    pub fn reinstate(&self) {
        let now = OffsetDateTime::now_utc();
        let mut state = self.state();
        let over: Vec<NodeId> = state
            .banned
            .iter()
            .filter(|(_, k)| k.last_ban_time <= now)
            .map(|(id, _)| *id)
            .collect();
        for id in over {
            if let Some(known) = state.banned.remove(&id) {
                let i = self.new_bucket(&known.addr, &known.src);
                state.insert_new(known, i, now);
            }
        }
    }

    /// Picks an address to dial. `new_bias`, from 0 to 100, is how much to
    /// prefer new addresses. Can return `None` when only one kind is known.
    pub fn pick(&self, new_bias: u32) -> Option<NetAddress> {
        let state = self.state();
        let bias = f64::from(new_bias.min(100));
        let old = (state.count(OLD) as f64).sqrt() * (100.0 - bias);
        let new = (state.count(NEW) as f64).sqrt() * bias;
        let mut rng = rand::thread_rng();
        let pick_old = (old + new) * rng.gen::<f64>() < old;
        // By bucket first, so a crowded bucket is no likelier than another.
        let buckets = if pick_old { &state.old } else { &state.new };
        let bucket =
            buckets.iter().filter(|b| !b.is_empty()).choose(&mut rng)?;
        state.known.get(bucket.choose(&mut rng)?).map(|k| k.addr)
    }

    /// Random addresses to send to a peer: 23% of the book, within limits.
    pub fn selection(&self) -> Vec<NetAddress> {
        let state = self.state();
        let all = state.known.values().map(|k| k.addr);
        all.choose_multiple(
            &mut rand::thread_rng(),
            selection_size(state.known.len()),
        )
    }

    /// Like [`Self::selection`], with `new_percent` new addresses if there are
    /// enough of both kinds.
    pub fn selection_with_bias(&self, new_percent: usize) -> Vec<NetAddress> {
        let state = self.state();
        let size = selection_size(state.known.len());
        let wanted = (size * new_percent.min(100) + 50) / 100;
        let mut picked =
            state.pick(NEW, wanted.max(size.saturating_sub(state.count(OLD))));
        picked.extend(state.pick(OLD, size - picked.len()));
        picked
    }

    fn new_bucket(&self, addr: &NetAddress, source: &NetAddress) -> usize {
        let (group, from) =
            (group(addr, self.strict), group(source, self.strict));
        let slot = self.hasher.hash_one((group, &from)) % NEW_BUCKETS_PER_GROUP;
        (self.hasher.hash_one((from, slot)) % NEW_BUCKETS as u64) as usize
    }

    fn old_bucket(&self, addr: &NetAddress) -> usize {
        let slot = self.hasher.hash_one(addr) % OLD_BUCKETS_PER_GROUP;
        (self.hasher.hash_one((group(addr, self.strict), slot))
            % OLD_BUCKETS as u64) as usize
    }
}

impl AddressBook for AddrBook {
    fn add_configured(&self, peers: &[NetAddress]) {
        for peer in peers {
            if let Err(err) = self.add(*peer, *peer) {
                tracing::debug!(%peer, %err, "did not add a configured peer to the book");
            }
        }
        if let Err(err) = self.save() {
            tracing::error!(%err, "could not save the address book");
        }
    }

    fn mark_good(&self, id: &NodeId) {
        AddrBook::mark_good(self, id);
    }
}

fn selection_size(known: usize) -> usize {
    known
        .min(MIN_SELECTION)
        .max(known * 23 / 100)
        .min(MAX_SELECTION)
}

/// The network an address belongs to: the /16 for IPv4, the /32 for IPv6, and
/// the IPv4 network inside a tunnel address.
fn group(addr: &NetAddress, strict: bool) -> String {
    if strict && addr.local() {
        return "local".into();
    }
    if strict && !addr.routable() {
        return "unroutable".into();
    }
    let v4 = |a: u8, b: u8| Ipv4Addr::new(a, b, 0, 0).to_string();
    let ip = match addr.ip {
        IpAddr::V4(ip) => {
            let [a, b, ..] = ip.octets();
            return v4(a, b);
        }
        IpAddr::V6(ip) => ip,
    };
    let bytes = ip.octets();
    match ip.segments() {
        // Translated and NAT64 addresses end in the IPv4 address.
        [0, 0, 0, 0, 0xffff, 0, ..] | [0x64, 0xff9b, 0, 0, 0, 0, ..] => {
            v4(bytes[12], bytes[13])
        }
        // 6to4 has it after the prefix, and Teredo at the end, inverted.
        [0x2002, ..] => v4(bytes[2], bytes[3]),
        [0x2001, 0, ..] => v4(!bytes[12], !bytes[13]),
        // Tor addresses carried in OnionCat's range.
        [0xfd87, 0xd87e, 0xeb43, ..] => format!("tor:{}", bytes[6] & 0xf),
        // Hurricane Electric hands out /32s to customers, so look at /36.
        [0x2001, 0x470, third, ..] => {
            Ipv6Addr::new(0x2001, 0x470, third & 0xf000, 0, 0, 0, 0, 0)
                .to_string()
        }
        [first, second, ..] => {
            Ipv6Addr::new(first, second, 0, 0, 0, 0, 0, 0).to_string()
        }
    }
}

#[cfg(test)]
#[path = "book_test.rs"]
mod tests;
